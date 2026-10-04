package vss

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Артефакт — tar-поток каталога базы (design-doc §0.1, v1.2). Не сырой
// 1Cv8.1CD: рядом с базой живут журнал регистрации и метка-файл, и терять их
// при восстановлении нельзя. tar пишется и читается потоком — стратегия
// остаётся потоковой (§9.2 мастера), staging под копию не нужен.

var (
	// ErrNoDatabase — в артефакте нет 1Cv8.1CD.
	ErrNoDatabase = errors.New("в копии нет файла базы " + DatabaseFile)
	// ErrUnsafeEntry — путь в архиве выводит за каталог восстановления.
	ErrUnsafeEntry = errors.New("в копии путь за пределами каталога базы")
)

// writeArchive пишет каталог базы root в tar-поток w.
//
// root — путь ВНУТРИ снимка: живой каталог стратегия не читает, база под
// пользователями меняется на ходу (инв. 17).
func writeArchive(ctx context.Context, root string, w io.Writer) error {
	tw := tar.NewWriter(w)

	err := filepath.WalkDir(root, func(full string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			// Нечитаемый кусок каталога базы — это неполная копия, а не повод
			// молча пропустить: выдать её за целую нельзя.
			return fmt.Errorf("прочитать %s: %w", full, walkErr)
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return fmt.Errorf("путь %s вне каталога базы: %w", full, err)
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)

		if entry.IsDir() {
			if !included(rel, true) {
				return fs.SkipDir
			}
			// Вложенная база — отдельный источник со своей защитой, а не часть
			// этой копии.
			if _, err := os.Stat(filepath.Join(full, DatabaseFile)); err == nil {
				return fs.SkipDir
			}
			info, err := entry.Info()
			if err != nil {
				return fmt.Errorf("прочитать %s: %w", full, err)
			}
			return tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeDir,
				Name:     rel + "/",
				Mode:     0o750,
				ModTime:  info.ModTime(),
			})
		}
		// Ссылки и устройства в каталоге базы не живут; встретилось — не наше.
		if !entry.Type().IsRegular() || !included(rel, false) {
			return nil
		}
		return writeFile(ctx, tw, full, rel)
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

func writeFile(ctx context.Context, tw *tar.Writer, full, rel string) error {
	file, err := os.Open(full)
	if err != nil {
		return fmt.Errorf("открыть %s: %w", full, err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("прочитать %s: %w", full, err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     rel,
		Size:     info.Size(),
		Mode:     0o640,
		ModTime:  info.ModTime(),
	}); err != nil {
		return fmt.Errorf("записать заголовок %s: %w", rel, err)
	}
	// Снимок неизменен, поэтому размер из Stat — окончательный. Разошёлся —
	// значит, читали не снимок, и такой копии верить нельзя.
	copied, err := io.Copy(tw, contextReader{ctx: ctx, r: file})
	if err != nil {
		return fmt.Errorf("скопировать %s: %w", rel, err)
	}
	if copied != info.Size() {
		return fmt.Errorf("%s изменился во время копирования: ожидалось %d байт, прочитано %d", rel, info.Size(), copied)
	}
	return nil
}

// inspectArchive читает артефакт целиком и проверяет его структуру: есть файл
// базы, заголовок разбирается, размер сходится с заголовком, пути не выводят
// наружу. На диск ничего не пишется.
func inspectArchive(r io.Reader) (Header, error) {
	var (
		header Header
		seen   bool
	)
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Header{}, fmt.Errorf("разобрать копию: %w", err)
		}
		rel, err := safeName(h.Name)
		if err != nil {
			return Header{}, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if !isDatabaseFile(rel) {
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return Header{}, fmt.Errorf("прочитать %s из копии: %w", rel, err)
			}
			continue
		}
		if seen {
			return Header{}, fmt.Errorf("в копии два файла %s", DatabaseFile)
		}
		seen = true
		if header, err = checkDatabase(tr, h.Size); err != nil {
			return Header{}, err
		}
	}
	if !seen {
		return Header{}, ErrNoDatabase
	}
	return header, nil
}

// checkDatabase читает файл базы потоком: заголовок и затем всё остальное,
// чтобы сверить фактическую длину с заголовком.
func checkDatabase(r io.Reader, declared int64) (Header, error) {
	header, err := ReadHeader(r)
	if err != nil {
		return Header{}, err
	}
	var head int64
	if header.hasServicePages() {
		buf := make([]byte, header.servicePagesSpan())
		n, err := io.ReadFull(r, buf)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return Header{}, fmt.Errorf("прочитать файл базы из копии: %w", err)
		}
		if err := header.checkServicePages(buf[:n]); err != nil {
			return Header{}, err
		}
		head = int64(n)
	}
	rest, err := io.Copy(io.Discard, r)
	if err != nil {
		return Header{}, fmt.Errorf("прочитать файл базы из копии: %w", err)
	}
	actual := headerSize + head + rest
	if actual != declared {
		return Header{}, fmt.Errorf("%w: в архиве заявлено %d байт, прочитано %d", ErrSizeMismatch, declared, actual)
	}
	return header, header.CheckSize(actual)
}

// extractArchive раскладывает артефакт в каталог dir (обычно — временный,
// рядом с целью восстановления) и проверяет файл базы так же, как verify.
func extractArchive(ctx context.Context, r io.Reader, dir string) (Header, error) {
	var (
		header Header
		seen   bool
	)
	tr := tar.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return Header{}, err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Header{}, fmt.Errorf("разобрать копию: %w", err)
		}
		rel, err := safeName(h.Name)
		if err != nil {
			return Header{}, err
		}
		target := filepath.Join(dir, filepath.FromSlash(rel))

		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o750); err != nil {
				return Header{}, fmt.Errorf("создать каталог %s: %w", target, err)
			}
			continue
		case tar.TypeReg:
		default:
			continue
		}

		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return Header{}, fmt.Errorf("создать каталог %s: %w", filepath.Dir(target), err)
		}
		if err := extractFile(ctx, tr, target, h); err != nil {
			return Header{}, err
		}
		if isDatabaseFile(rel) {
			if seen {
				return Header{}, fmt.Errorf("в копии два файла %s", DatabaseFile)
			}
			seen = true
			if header, err = checkExtracted(target); err != nil {
				return Header{}, err
			}
		}
	}
	if !seen {
		return Header{}, ErrNoDatabase
	}
	return header, nil
}

func extractFile(ctx context.Context, tr *tar.Reader, target string, h *tar.Header) error {
	file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("создать %s: %w", target, err)
	}
	written, err := io.Copy(file, contextReader{ctx: ctx, r: tr})
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("распаковать %s: %w", h.Name, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("закрыть %s: %w", target, err)
	}
	if written != h.Size {
		return fmt.Errorf("%s распакован не целиком: %d из %d байт", h.Name, written, h.Size)
	}
	if !h.ModTime.IsZero() {
		_ = os.Chtimes(target, h.ModTime, h.ModTime)
	}
	return nil
}

func checkExtracted(path string) (Header, error) {
	file, err := os.Open(path)
	if err != nil {
		return Header{}, fmt.Errorf("открыть восстановленную базу: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return Header{}, fmt.Errorf("прочитать восстановленную базу: %w", err)
	}
	header, err := ReadHeader(file)
	if err != nil {
		return Header{}, err
	}
	if err := header.CheckSize(info.Size()); err != nil {
		return Header{}, err
	}
	if header.hasServicePages() {
		buf := make([]byte, header.servicePagesSpan())
		if _, err := io.ReadFull(file, buf); err != nil {
			return Header{}, fmt.Errorf("прочитать служебные страницы базы: %w", err)
		}
		if err := header.checkServicePages(buf); err != nil {
			return Header{}, err
		}
	}
	return header, nil
}

// safeName не даёт архиву вывести запись за каталог восстановления. Артефакт
// пишем мы сами, но читаем его с назначения, куда мог дотянуться кто угодно.
func safeName(name string) (string, error) {
	clean := path.Clean(strings.TrimSuffix(strings.ReplaceAll(name, `\`, "/"), "/"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") ||
		path.IsAbs(clean) || filepath.VolumeName(filepath.FromSlash(clean)) != "" {
		return "", fmt.Errorf("%w: %q", ErrUnsafeEntry, name)
	}
	return clean, nil
}

// contextReader обрывает долгое копирование по отмене задачи: база в десятки
// гигабайт не должна дочитываться, когда задача уже никому не нужна.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
