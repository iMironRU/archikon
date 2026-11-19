// Package vss — реализация метода `vss`: полная копия файловой базы 1С из
// теневой копии тома (Volume Shadow Copy).
//
// Основание: archikon.md §8.1, design-doc §4.1, §0.1 (v1.2).
//
// Класс — Snapshot, консистентность — crash. База читается не вживую, а из
// снимка тома: пользователи продолжают работать (инв. 17), а копия получается
// такой, какой база была бы после внезапного отключения питания. Писателя VSS,
// который довёл бы её до application-consistent, у файловой базы нет: клиенты
// 1С открывают файл напрямую, сервиса, способного сбросить их кэши, на хосте
// файла нет (мастер §15, решение v1.2). Поэтому восстановимость каждой копии
// подтверждает verify, а не обещает метод.
//
// Снимок — только как полный (инв. 3): из него читается весь каталог базы,
// дельты томов не используются.
package vss

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/archikon/archikon/internal/onec"
	"github.com/archikon/archikon/pkg/sdk"
)

// Strategy — реализация контракта метода.
type Strategy struct {
	snapshots Snapshotter

	// Снимки, которые не удалось освободить сразу. Cleanup ядро зовёт всегда
	// (инв. 23) — он и добирает их, чтобы снимок не пережил задачу.
	mu      sync.Mutex
	unfreed []Snapshot

	// facts — как снят последний артефакт (v1.40). Читается ядром сразу после
	// Produce и уезжает в meta.yml; без этого «crash-consistent» остаётся
	// знанием разработчика, а не свойством копии.
	factsMu sync.Mutex
	facts   sdk.SnapFacts
}

var _ sdk.MethodStrategy = (*Strategy)(nil)

// SnapshotFacts — что ядро пишет в meta.yml точки.
func (s *Strategy) SnapshotFacts() sdk.SnapFacts {
	s.factsMu.Lock()
	defer s.factsMu.Unlock()
	return s.facts
}

// New — стратегия с теневым копированием этой платформы. stateDir — каталог
// состояния инстанса: там ведётся журнал выданных снимков, по которому на
// старте убираются сироты прерванных задач. Пусто — без журнала (годится для
// проверки, восстановления и подбора метода — там снимков не снимают).
func New(stateDir string) *Strategy { return NewWithSnapshotter(platformSnapshotter(stateDir)) }

// NewWithSnapshotter — стратегия с заданным источником снимков (для тестов и
// для будущих реализаций снимков тома).
func NewWithSnapshotter(s Snapshotter) *Strategy { return &Strategy{snapshots: s} }

func (s *Strategy) Manifest() sdk.MethodManifest {
	return sdk.MethodManifest{
		ClassType:        sdk.ClassSnapshot,
		ConsistencyLevel: sdk.ConsistencyCrash,
		// tar пишется потоком прямо из снимка: staging под копию не нужен.
		SupportsStreaming:     true,
		Platform:              sdk.PlatformWindows,
		ProvidesLineage:       false, // у файловой базы родословной нет: = native_id (§6.1)
		ProvidesRestoreSignal: false, // истории восстановлений у файла нет (§6.1)
		VerifyRequiresFile:    false, // структуру проверяем на лету, без распаковки
		// Restore — из файла: ядро сначала сверяет хеш всего артефакта и лишь
		// потом отдаёт его стратегии. Затирать живую базу копией, целость
		// которой ещё не доказана, нельзя.
		RestoreRequiresFile: true,
		ManagedCompatible:   false,
	}
}

func (s *Strategy) Probe(_ context.Context, conn sdk.ConnectionInfo) (sdk.ProbeResult, error) {
	dir, err := onec.FileDir(conn.Conn1C)
	if err != nil {
		return impossible(err.Error()), nil
	}
	if isUNC(dir) {
		return impossible(fmt.Sprintf(
			"база %s на сетевой шаре: снимок тома снимается там, где лежит файл, — Архикон нужно ставить на файловый сервер", dir)), nil
	}

	file, err := os.Open(filepath.Join(dir, DatabaseFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return impossible(fmt.Sprintf("файл базы %s не найден", filepath.Join(dir, DatabaseFile))), nil
	case err == nil:
		_, headerErr := ReadHeader(file)
		_ = file.Close()
		if errors.Is(headerErr, ErrNotInfobase) {
			return impossible(fmt.Sprintf("%s: %v", dir, headerErr)), nil
		}
		// Прочие ошибки открытия (база занята монопольно) снимку не помеха:
		// читать будем не живой файл, а снимок.
	}

	if err := s.snapshots.Check(); err != nil {
		return sdk.ProbeResult{Status: sdk.ProbeDegraded, Reasons: []string{err.Error()}}, nil
	}
	return sdk.ProbeResult{Status: sdk.ProbeOK}, nil
}

// Estimate — размер того, что войдёт в копию. Поток — значит, staging не
// нужен; но если назначение потока не принимает, ядро стейджит, и размер под
// staging тот же.
func (s *Strategy) Estimate(_ context.Context, conn sdk.ConnectionInfo) (sdk.EstimateSize, error) {
	dir, err := onec.FileDir(conn.Conn1C)
	if err != nil {
		return sdk.EstimateSize{}, err
	}
	var total int64
	err = filepath.WalkDir(dir, func(full string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			if !included(rel, true) {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || !included(rel, false) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return sdk.EstimateSize{}, fmt.Errorf("оценить размер базы %s: %w", dir, err)
	}
	return sdk.EstimateSize{StagingBytes: total, FinalBytes: total}, nil
}

// Produce снимает снимок тома и пишет каталог базы из снимка в поток ядра.
func (s *Strategy) Produce(
	ctx context.Context, conn sdk.ConnectionInfo, target sdk.ProduceTarget,
) (sdk.ProduceResult, error) {
	dir, err := onec.FileDir(conn.Conn1C)
	if err != nil {
		return sdk.ProduceResult{}, err
	}

	out, closeOut, err := openTarget(target)
	if err != nil {
		return sdk.ProduceResult{}, err
	}

	// Открыта ли база прямо сейчас. Ответ не меняет решения снимать копию:
	// снимок тома согласован на уровне файловой системы, и открытая база не
	// портит его. Но это факт для meta.yml и для предупреждения при
	// восстановлении, и он нужен до снимка: после него файл уже из снимка.
	s.setFacts(sdk.SnapFacts{Mode: "crash-consistent", Paused: false,
		InUse: infobaseInUse(filepath.Join(dir, DatabaseFile))})

	snap, err := s.snapshots.Snapshot(ctx, dir)
	if err != nil {
		_ = closeOut()
		return sdk.ProduceResult{}, fmt.Errorf("снять снимок тома для %s: %w", dir, err)
	}
	// Снимок держит место на томе (copy-on-write) — освобождаем, как только
	// копия ушла. Не освободился — Cleanup повторит (инв. 23).
	defer s.release(snap)

	// Сначала убеждаемся, что в снимке целая база: лить гигабайты, чтобы потом
	// verify сказал «не восстановима», бессмысленно. Снимок crash-consistent и
	// мог прийтись на момент, когда платформа дописывала файл.
	if _, err := checkExtracted(filepath.Join(snap.Path(), DatabaseFile)); err != nil {
		_ = closeOut()
		if errors.Is(err, fs.ErrNotExist) {
			// Вживую файл есть (Probe его видел), а в снимке нет — так бывает,
			// когда *.1CD попал в исключения теневого копирования.
			return sdk.ProduceResult{}, fmt.Errorf(
				"файла базы нет в снимке тома — проверьте, не исключён ли он в реестре "+
					`HKLM\SYSTEM\CurrentControlSet\Control\BackupRestore\FilesNotToSnapshot: %w`, err)
		}
		return sdk.ProduceResult{}, fmt.Errorf("база в снимке не проходит проверку: %w", err)
	}

	counter := &countingWriter{w: out}
	if err := writeArchive(ctx, snap.Path(), counter); err != nil {
		_ = closeOut()
		return sdk.ProduceResult{}, err
	}
	if err := closeOut(); err != nil {
		return sdk.ProduceResult{}, err
	}
	return sdk.ProduceResult{BytesWritten: counter.n}, nil
}

// ValidateRestorability — структурная проверка копии: архив читается целиком,
// файл базы на месте, заголовок разбирается, длина сходится с заголовком.
//
// Это не chdbfl: страницы внутри базы не проверяются. Но оборванную,
// усечённую или подменённую копию проверка ловит, а целостность байтов
// гарантируют хеш и AEAD ядра.
func (s *Strategy) ValidateRestorability(
	_ context.Context, _ sdk.ConnectionInfo, artifact sdk.ArtifactSource,
) (bool, error) {
	r, closeR, err := openArtifact(artifact)
	if err != nil {
		return false, err
	}
	defer closeR()

	recorder := &readRecorder{r: r}
	if _, err := inspectArchive(recorder); err != nil {
		if recorder.err != nil {
			// Оборвалось чтение, а не структура: это транспорт или
			// расшифровка. Приговор копии выносит ядро — оно знает, что из
			// этого порча, а что сеть.
			return false, recorder.err
		}
		// Структура не та — копия не восстановима (инв. 21).
		return false, nil
	}
	return true, nil
}

// Restore раскладывает копию в каталог target. Сырьё для классификации — только
// фактическая координата: родословной у файловой базы нет (§6.1), тип события
// определяет ядро (инв. 19).
func (s *Strategy) Restore(
	ctx context.Context, _ sdk.ConnectionInfo, artifact sdk.ArtifactSource,
	target string, mode string,
) (sdk.RestoreEvidence, error) {
	if mode != sdk.ModeSafeNewInstance && mode != sdk.ModeDestructiveOverwrite {
		return sdk.RestoreEvidence{}, fmt.Errorf("неизвестный режим восстановления %q", mode)
	}
	if isUNC(target) {
		return sdk.RestoreEvidence{}, fmt.Errorf("восстановление на сетевую шару %s не поддерживается: укажите локальный каталог", target)
	}
	r, closeR, err := openArtifact(artifact)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	defer closeR()

	if _, err := restoreInto(ctx, r, target, mode == sdk.ModeDestructiveOverwrite); err != nil {
		return sdk.RestoreEvidence{}, fmt.Errorf("восстановить базу в %s: %w", target, err)
	}
	return sdk.RestoreEvidence{ActualCoordinate: target}, nil
}

// ReadLineage: внешней родословной у файловой базы не существует — она равна
// native_id (§6.1), искать её негде и незачем.
func (s *Strategy) ReadLineage(context.Context, sdk.ConnectionInfo) (string, error) {
	return "", nil
}

// ReadRestoreSignal: истории восстановлений у файла нет (§6.1); restore мимо
// Архикона ловят путь-в-метке и сохранённый id, это работа сканера.
func (s *Strategy) ReadRestoreSignal(context.Context, sdk.ConnectionInfo) (sdk.RestoreSignal, error) {
	return sdk.RestoreSignal{}, nil
}

// Cleanup убирает временный файл и добирает снимки, которые не освободились
// по ходу задачи. Зовётся всегда (инв. 23): «уже убрано» — успех.
func (s *Strategy) Cleanup(_ context.Context, tempPath string) error {
	var errs []error
	if tempPath != "" {
		if err := os.Remove(tempPath); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("убрать временный файл %s: %w", tempPath, err))
		}
	}

	s.mu.Lock()
	pending := s.unfreed
	s.unfreed = nil
	s.mu.Unlock()
	for _, snap := range pending {
		if err := snap.Release(); err != nil {
			errs = append(errs, fmt.Errorf("освободить снимок тома: %w", err))
			s.mu.Lock()
			s.unfreed = append(s.unfreed, snap)
			s.mu.Unlock()
		}
	}
	return errors.Join(errs...)
}

func (s *Strategy) setFacts(f sdk.SnapFacts) {
	s.factsMu.Lock()
	s.facts = f
	s.factsMu.Unlock()
}

func (s *Strategy) release(snap Snapshot) {
	if err := snap.Release(); err != nil {
		s.mu.Lock()
		s.unfreed = append(s.unfreed, snap)
		s.mu.Unlock()
	}
}

func impossible(reason string) sdk.ProbeResult {
	return sdk.ProbeResult{Status: sdk.ProbeImpossible, Reasons: []string{reason}}
}

// isUNC — путь на сетевой шаре. Снимок тома снимается на машине, где лежит
// том, поэтому сетевую базу защищает Архикон, стоящий на файловом сервере.
func isUNC(path string) bool {
	return strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//")
}

// openTarget — куда писать: поток ядра или путь staging. Ровно одно из двух.
func openTarget(target sdk.ProduceTarget) (io.Writer, func() error, error) {
	switch {
	case target.Writer != nil && target.LocalPath != "":
		return nil, nil, errors.New("ядро дало и поток, и путь: куда писать — неясно")
	case target.Writer != nil:
		return target.Writer, func() error { return nil }, nil
	case target.LocalPath != "":
		file, err := os.OpenFile(target.LocalPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
		if err != nil {
			return nil, nil, fmt.Errorf("создать %s: %w", target.LocalPath, err)
		}
		return file, file.Close, nil
	default:
		return nil, nil, errors.New("ядро не дало ни потока, ни пути")
	}
}

func openArtifact(artifact sdk.ArtifactSource) (io.Reader, func(), error) {
	switch {
	case artifact.Reader != nil:
		return artifact.Reader, func() {}, nil
	case artifact.LocalPath != "":
		file, err := os.Open(artifact.LocalPath)
		if err != nil {
			return nil, nil, fmt.Errorf("открыть копию %s: %w", artifact.LocalPath, err)
		}
		return file, func() { _ = file.Close() }, nil
	default:
		return nil, nil, errors.New("ядро не дало артефакт ни потоком, ни путём")
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// readRecorder запоминает ошибку нижележащего потока — чтобы отличить
// «оборвалось чтение» от «прочиталось, но это не база».
type readRecorder struct {
	r   io.Reader
	err error
}

func (r *readRecorder) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}
