// Package local — плагин-назначение «папка» (локальный диск или примонтированная шара).
//
// Основание: archikon.md §9.1, design-doc §4.2.
//
// Ключ для плагина непрозрачен: строка, семантику задаёт ядро. Плагин лишь
// раскладывает её по подкаталогам и следит, чтобы ключ не увёл запись за
// пределы базового каталога.
package local

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/archikon/archikon/internal/fsutil"
	"github.com/archikon/archikon/pkg/sdk"
)

// Plugin — назначение на файловой системе.
type Plugin struct {
	// BaseDir — корень назначения. Всё, что плагин пишет и читает, лежит внутри.
	BaseDir string
}

// New создаёт плагин над каталогом; каталог заводится, если его ещё нет.
func New(baseDir string) (*Plugin, error) {
	abs, err := filepath.Abs(baseDir)
	if err != nil {
		return nil, fmt.Errorf("развернуть путь назначения %s: %w", baseDir, err)
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, fmt.Errorf("создать каталог назначения %s: %w", abs, err)
	}
	return &Plugin{BaseDir: abs}, nil
}

var (
	_ sdk.StoragePlugin  = (*Plugin)(nil)
	_ sdk.PartialSweeper = (*Plugin)(nil)
)

// Ошибки плагина.
var (
	ErrInvalidKey = errors.New("недопустимый ключ артефакта")
	ErrExists     = errors.New("ключ уже существует")
	ErrNotFound   = errors.New("ключ не найден")
)

// Manifest объявляет возможности честно — по ним ядро выбирает поведение
// (потоком или через staging, докачка или ретрай под новым ключом).
func (p *Plugin) Manifest() sdk.StorageManifest {
	return sdk.StorageManifest{
		PluginType:        sdk.StorageLocal,
		SupportsStreaming: true,
		// Папку можно удалить руками или шифровальщиком — это не WORM.
		// Immutable означает гарантию против удаления, включая злоумышленника
		// с доступом; локальная ФС такой гарантии не даёт.
		IsImmutable:       false,
		ServerSideEncrypt: false,
		SupportsResume:    false,
		SupportsRangeRead: true,
	}
}

// Put пишет артефакт. Перезапись запрещена (naming §4): существующий ключ —
// это либо ретрай, который разруливает ядро, либо баг; молча затирать нельзя,
// под затёртым ключом может лежать чужая живая точка.
//
// Запись идёт во временный файл и переименовывается в конце: оборванный put
// не оставит под настоящим ключом обрубок, который выглядит как готовый артефакт.
func (p *Plugin) Put(ctx context.Context, key string, r io.Reader, _ []byte) (int64, error) {
	full, err := p.resolve(key)
	if err != nil {
		return 0, err
	}
	if _, err := os.Stat(full); err == nil {
		return 0, fmt.Errorf("%w: %s", ErrExists, key)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("проверить ключ %s: %w", key, err)
	}

	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		return 0, fmt.Errorf("создать каталог для %s: %w", key, err)
	}

	tmp := full + ".part-" + randomSuffix()
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return 0, fmt.Errorf("создать временный файл для %s: %w", key, err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}

	written, err := io.Copy(f, &ctxReader{ctx: ctx, r: r})
	if err != nil {
		cleanup()
		return 0, fmt.Errorf("записать %s: %w", key, err)
	}
	// Данные на диск до переименования: иначе после сбоя питания под готовым
	// именем окажется пустой файл.
	if err := f.Sync(); err != nil {
		cleanup()
		return 0, fmt.Errorf("сбросить %s на диск: %w", key, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("закрыть %s: %w", key, err)
	}
	if err := os.Rename(tmp, full); err != nil {
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("зафиксировать %s: %w", key, err)
	}
	return written, nil
}

func (p *Plugin) Fetch(_ context.Context, key string, _ []byte) (io.ReadCloser, error) {
	full, err := p.resolve(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	if err != nil {
		return nil, fmt.Errorf("открыть %s: %w", key, err)
	}
	return f, nil
}

// FetchRange читает кусок — ядру это нужно для дешёвых проверок и докачки,
// не вытягивая терабайт целиком.
func (p *Plugin) FetchRange(_ context.Context, key string, offset, length int64, _ []byte) (io.ReadCloser, error) {
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("%w: смещение %d длина %d", ErrInvalidKey, offset, length)
	}
	full, err := p.resolve(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	if err != nil {
		return nil, fmt.Errorf("открыть %s: %w", key, err)
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("перейти к смещению %d в %s: %w", offset, key, err)
	}
	return &sectionReadCloser{Reader: io.LimitReader(f, length), closer: f}, nil
}

// List перечисляет ключи по лексикографическому префиксу.
// Незавершённые .part-файлы наружу не показываем: для ядра их не существует.
func (p *Plugin) List(_ context.Context, prefix string, _ []byte) ([]string, error) {
	var out []string
	err := filepath.WalkDir(p.BaseDir, func(fullPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(p.BaseDir, fullPath)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if strings.Contains(key, ".part-") {
			return nil
		}
		if strings.HasPrefix(key, prefix) {
			out = append(out, key)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("перечислить ключи по префиксу %q: %w", prefix, err)
	}
	sort.Strings(out)
	return out, nil
}

// SweepPartials убирает недописанные .part-файлы под префиксом — брошенные
// упавшим процессом (v1.22, sdk.PartialSweeper). Готовые ключи не трогает.
func (p *Plugin) SweepPartials(_ context.Context, prefix string, _ []byte) (int, error) {
	start := p.BaseDir
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		dir, err := p.resolve(prefix[:i])
		if err != nil {
			return 0, nil // такого каталога у канонических ключей не бывает
		}
		start = dir
	}
	removed := 0
	err := filepath.WalkDir(start, func(fullPath string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(p.BaseDir, fullPath)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if !strings.Contains(key, ".part-") || !strings.HasPrefix(key, prefix) {
			return nil
		}
		if err := os.Remove(fullPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("убрать недописанный %s: %w", key, err)
		}
		removed++
		return nil
	})
	return removed, err
}

// Delete удаляет артефакт. Ядро зовёт его только на не-immutable назначениях;
// здесь это разрешено — папка WORM не является.
func (p *Plugin) Delete(_ context.Context, key string, _ []byte) error {
	full, err := p.resolve(key)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Ротация идемпотентна: артефакта уже нет — цель достигнута.
			return nil
		}
		return fmt.Errorf("удалить %s: %w", key, err)
	}
	p.pruneEmptyDirs(filepath.Dir(full))
	return nil
}

// CheckIntegrity — shallow-проверка: артефакт на месте и того же размера.
// Восстановимость этим не доказывается: это дело стратегии (инв. 21).
func (p *Plugin) CheckIntegrity(_ context.Context, key string, expectedSize int64, _ []byte) (bool, error) {
	full, err := p.resolve(key)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("проверить %s: %w", key, err)
	}
	return info.Size() == expectedSize, nil
}

// CheckQuota — свободное и общее место тома. На нём стоит pre-flight (§5.1)
// и фоновый мониторинг: предупредить до того, как упрётся.
func (p *Plugin) CheckQuota(_ context.Context, _ []byte) (free, total int64, err error) {
	return fsutil.Free(p.BaseDir)
}

// resolve превращает ключ в путь внутри BaseDir и не выпускает наружу.
// Ключ приходит от ядра, но проверка дешёвая, а цена ошибки — запись мимо
// назначения.
func (p *Plugin) resolve(key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("%w: пустой", ErrInvalidKey)
	}
	if strings.ContainsRune(key, 0) {
		return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	// Ключ не нормализуем, а отвергаем: молча переписав его, плагин положил бы
	// артефакт не туда, где его записал в каталоге ядро.
	slashed := strings.ReplaceAll(key, "\\", "/")
	if slashed != path.Clean(slashed) || strings.HasPrefix(slashed, "/") {
		return "", fmt.Errorf("%w: %q не в канонической форме", ErrInvalidKey, key)
	}
	if filepath.IsAbs(key) || filepath.VolumeName(key) != "" {
		return "", fmt.Errorf("%w: %q абсолютный", ErrInvalidKey, key)
	}

	full := filepath.Join(p.BaseDir, filepath.FromSlash(slashed))
	rel, err := filepath.Rel(p.BaseDir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q выводит за пределы назначения", ErrInvalidKey, key)
	}
	return full, nil
}

// pruneEmptyDirs подчищает опустевшие подкаталоги источника после ротации,
// не трогая корень назначения. Ошибки игнорируются: непустой каталог — норма.
func (p *Plugin) pruneEmptyDirs(dir string) {
	for dir != p.BaseDir && strings.HasPrefix(dir, p.BaseDir) {
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

func randomSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Суффикс нужен лишь для уникальности временного имени; O_EXCL
		// в любом случае не даст двум писателям столкнуться молча.
		return "fallback"
	}
	return hex.EncodeToString(b[:])
}

// ctxReader прерывает длинную заливку по отмене контекста: без него put на
// терабайт игнорировал бы остановку задачи.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type sectionReadCloser struct {
	io.Reader
	closer io.Closer
}

func (s *sectionReadCloser) Close() error { return s.closer.Close() }
