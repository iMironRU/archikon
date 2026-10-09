package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// Уборка следов, которые оставляет задача, оборванная падением демона
// (v1.22, инв. 23). На штатном и аварийном пути временное убирается самой
// задачей; здесь — то, что пережило убитый процесс или выключенную машину.

// SweepStagingDir очищает staging ядра целиком. Зовётся на старте демона,
// до API и планировщика: ни одна задача ещё не идёт, всё в каталоге —
// брошенное. Там бывает и снимок состояния для самобэкапа — открытым
// текстом, ему тем более не место на диске.
func SweepStagingDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("прочитать staging %s: %w", dir, err)
	}
	var removed []string
	var errs []error
	for _, e := range entries {
		full := filepath.Join(dir, e.Name())
		if err := os.RemoveAll(full); err != nil {
			errs = append(errs, fmt.Errorf("убрать %s: %w", full, err))
			continue
		}
		removed = append(removed, e.Name())
	}
	return removed, errors.Join(errs...)
}

// staleAfter — с какого возраста файл копии для проверки в чужом каталоге
// (staging SQL Server) считается брошенным. Каталог могут делить несколько
// баз и даже несколько инстансов, поэтому решает возраст, а не «сейчас никто
// не пишет»: проверка и восстановление сутки не длятся.
const staleAfter = 24 * time.Hour

// verifyTempPrefix и verifyTempExt — имя временной копии для проверки и
// восстановления (openArtifact). Уборка узнаёт по ним только свой мусор.
const (
	verifyTempPrefix = "archikon_"
	verifyTempExt    = ".verify"
)

// sweepStaleVerifyCopies убирает брошенные копии для проверки в каталоге,
// который назвала стратегия (staging SQL Server). Ошибки не поднимаются:
// мусор — не повод валить проверку.
func sweepStaleVerifyCopies(dir string, now time.Time) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, verifyTempPrefix) || !strings.HasSuffix(name, verifyTempExt) {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < staleAfter {
			continue
		}
		if os.Remove(filepath.Join(dir, name)) == nil {
			removed++
		}
	}
	return removed
}

// sweepPartials просит плагин убрать недописанные временные файлы под
// префиксом (sdk.PartialSweeper). Плагин без временных имён (S3, Диск) этого
// не умеет — и не нужно. На immutable-назначении не удаляем ничего.
// Ошибки не поднимаются: мусор — не повод терять копию.
func sweepPartials(ctx context.Context, storage sdk.StoragePlugin, prefix string, creds []byte) int {
	sweeper, ok := storage.(sdk.PartialSweeper)
	if !ok || storage.Manifest().IsImmutable {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	removed, _ := sweeper.SweepPartials(ctx, prefix, creds)
	return removed
}
