package vss

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var (
	// ErrTargetOccupied — в каталоге цели уже есть база, а режим не разрешает
	// её затирать.
	ErrTargetOccupied = errors.New("в каталоге цели уже есть база: нужен режим DESTRUCTIVE_OVERWRITE")
	// ErrInfobaseInUse — базу цели держат открытой. Пользователей не выгоняем
	// (инв. 17) и при восстановлении тоже: сеансы закрывает оператор.
	ErrInfobaseInUse = errors.New("база в каталоге цели открыта: закройте сеансы 1С и повторите")
)

// logDir — журнал регистрации. При восстановлении поверх его файлы в цели НЕ
// заменяются копией, а только дополняются недостающими: текущий файл журнала
// новее копии, и замена стёрла бы записи после момента снятия. Журнал — это
// история, а не состояние базы, откатывать его вместе с данными незачем.
const logDir = "1cv8log"

// restoreInto восстанавливает базу из потока артефакта в каталог target.
//
// Порядок такой, чтобы ни на одном шаге цель не осталась без базы:
//  1. копия целиком распаковывается во временный каталог рядом с целью
//     (тот же том — переносы атомарны) и проверяется как при verify;
//  2. при затирании живой файл базы отодвигается в сторону — если базу держат
//     открытой, именно здесь это и выясняется, пока ничего не тронуто;
//  3. файлы переносятся на место; при сбое отодвинутая база возвращается.
func restoreInto(ctx context.Context, artifact io.Reader, target string, overwrite bool) (Header, error) {
	if !filepath.IsAbs(target) {
		return Header{}, fmt.Errorf("каталог восстановления должен быть абсолютным путём: %q", target)
	}
	target = filepath.Clean(target)
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return Header{}, fmt.Errorf("создать каталог %s: %w", parent, err)
	}

	dbPath := filepath.Join(target, DatabaseFile)
	_, err := os.Stat(dbPath)
	occupied := err == nil
	if occupied && !overwrite {
		return Header{}, fmt.Errorf("%w (%s)", ErrTargetOccupied, target)
	}
	if occupied {
		// Открытую базу выясняем до распаковки гигабайт, а не после. Перед
		// подменой проверка повторится: сеанс мог открыться за это время.
		if err := assertNotInUse(dbPath); err != nil {
			return Header{}, err
		}
	}

	stage, err := os.MkdirTemp(parent, filepath.Base(target)+".archikon-restore-*")
	if err != nil {
		return Header{}, fmt.Errorf("создать временный каталог восстановления: %w", err)
	}
	defer func() { _ = os.RemoveAll(stage) }()

	header, err := extractArchive(ctx, artifact, stage)
	if err != nil {
		return Header{}, err
	}

	// Цели нет совсем — переносим временный каталог целиком, одним шагом.
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(stage, target); err != nil {
			return Header{}, fmt.Errorf("перенести восстановленную базу в %s: %w", target, err)
		}
		return header, nil
	}

	aside := ""
	if occupied {
		if err := assertNotInUse(dbPath); err != nil {
			return Header{}, err
		}
		aside = dbPath + ".archikon-old"
		if err := os.Rename(dbPath, aside); err != nil {
			return Header{}, fmt.Errorf("%w: %v", ErrInfobaseInUse, err)
		}
	}

	if err := mergeInto(stage, target, ""); err != nil {
		if aside != "" {
			// Возвращаем прежнюю базу: лучше старая целая, чем ничья.
			_ = os.Rename(aside, dbPath)
		}
		return Header{}, err
	}
	if aside != "" {
		// Затирание и было заказано (DESTRUCTIVE_OVERWRITE) — прежняя база
		// больше не нужна. Не удалилась — не повод проваливать восстановление.
		_ = os.Remove(aside)
	}
	return header, nil
}

// mergeInto переносит содержимое src в dst: каталоги сливаются, файлы
// заменяют одноимённые — кроме файлов журнала регистрации, см. logDir.
// Файлы цели, которых нет в копии (DoNotCopy.txt, индексы), не трогаются.
func mergeInto(src, dst, rel string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return fmt.Errorf("прочитать %s: %w", src, err)
	}
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return fmt.Errorf("создать каталог %s: %w", dst, err)
	}
	for _, entry := range entries {
		from := filepath.Join(src, entry.Name())
		to := filepath.Join(dst, entry.Name())
		childRel := entry.Name()
		if rel != "" {
			childRel = rel + "/" + entry.Name()
		}

		if entry.IsDir() {
			if err := mergeInto(from, to, childRel); err != nil {
				return err
			}
			continue
		}
		if underLog(childRel) {
			if _, err := os.Stat(to); err == nil {
				continue
			}
		}
		if err := os.Rename(from, to); err != nil {
			return fmt.Errorf("перенести %s на место: %w", childRel, err)
		}
	}
	return nil
}

func underLog(rel string) bool {
	first, _, _ := strings.Cut(strings.ToLower(rel), "/")
	return first == logDir && strings.Contains(rel, "/")
}
