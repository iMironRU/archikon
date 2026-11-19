package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/naming"
	"github.com/archikon/archikon/pkg/sdk"
)

// Keyring — то, что оркестратору нужно от связки ключей. Интерфейс, а не
// структура: задача не должна уметь ничего сверх «выдай ключ новой точке».
type Keyring interface {
	NewDEK() (dek, wrapped []byte, err error)
	// SavePointKeyWith кладёт DEK точки через транзакцию задачи: точка и её
	// ключ появляются вместе или не появляются вовсе.
	SavePointKeyWith(ctx context.Context, exec crypto.Execer, pointID string, wrapped []byte) error
}

// BackupRequest — всё, что ядро собрало для одной задачи.
type BackupRequest struct {
	// TaskID — номер задачи. Пусто — ядро выдаст сам; задача по требованию
	// получает номер заранее, чтобы оператор видел её в истории (v1.9).
	TaskID string

	SourceRef  string
	SourceName string // настоящее имя базы, для meta.yml
	// SourceConfiguration — конфигурация файловой базы на момент снятия.
	// В meta.yml она объясняет, что за база внутри архива, без распаковки.
	SourceConfiguration string
	Engine              string
	Lineage             string
	Coordinate          string
	DataCategory        string
	PolicyID            string
	PolicyVersion       int
	PolicyName          string
	MethodName          string // реализация: mssql_native, pg_dump, vss…

	Method  sdk.MethodStrategy
	Storage sdk.StoragePlugin
	Conn    sdk.ConnectionInfo

	DestinationID  string
	StorageCreds   []byte
	NamingTemplate string
	Translit       bool

	// StagingDir — куда ядро стейджит, если поток невозможен.
	StagingDir  string
	StagingFree int64

	GFS      GFS
	Timezone string

	// Encrypt — шифровать артефакт. At-rest обязателен (§12.1); выключается
	// только осознанно, для назначений с собственным шифрованием под контролем
	// оператора.
	Encrypt bool

	// Meter — ход задачи для оператора (v1.12). Пусто — не ведётся.
	Meter *Meter

	// StartedBy — кто запустил: StartedBySchedule или StartedByOperator (v1.14).
	StartedBy string
}

// BackupResult — что осталось после задачи.
type BackupResult struct {
	TaskID   string
	PointID  string
	Key      string
	Size     int64
	Hash     string
	Duration time.Duration

	// Как снят артефакт (v1.40): снимок тома crash-consistent, и при
	// восстановлении это важно. Хранится рядом с точкой, чтобы не читать
	// meta.yml из хранилища ради предупреждения.
	SnapshotMode   string
	SnapshotPaused bool
	SnapshotInUse  bool
}

// ErrTaskAlreadyRunning — семафор источника занят (инв. 22). Не ошибка,
// а сигнал оркестратору: отложить, а не падать.
var ErrTaskAlreadyRunning = errors.New("по источнику уже идёт задача бэкапа")

// RunBackup проводит задачу от семафора до точки в каталоге.
//
// Порядок шагов — не стилистика, а требование модели:
//   - семафор до всего (инв. 22): вторая задача на источник не запускается;
//   - Cleanup через defer (инв. 23): зовётся и на аварийном пути;
//   - meta.yml последним (инв. 4): пока его нет, точка неполна и в каталог
//     не попадает — именно так отличается недописанная копия от готовой;
//   - запись точки в БД — уже после того, как артефакт и спутник легли на
//     назначение: каталог не должен обещать то, чего на назначении нет.
func RunBackup(
	ctx context.Context, db *sql.DB, kr Keyring, req BackupRequest,
) (BackupResult, error) {
	started := time.Now()
	res := BackupResult{TaskID: req.TaskID}
	if res.TaskID == "" {
		res.TaskID = uuid.NewString()
	}

	if err := openTask(ctx, db, res.TaskID, req); err != nil {
		return res, err
	}

	// Единственный путь наружу — через закрытие задачи: незакрытая RUNNING-задача
	// навсегда заняла бы семафор источника.
	finish := func(err error) (BackupResult, error) {
		if err != nil {
			_ = closeTask(ctx, db, res.TaskID, "FAILED", "", err.Error())
			return res, err
		}
		if err := closeTask(ctx, db, res.TaskID, "SUCCESS", res.PointID, ""); err != nil {
			return res, err
		}
		res.Duration = time.Since(started)
		return res, nil
	}

	pre, err := Preflight(ctx, PreflightRequest{
		Method:      req.Method,
		Storage:     req.Storage,
		Conn:        req.Conn,
		Creds:       req.StorageCreds,
		StagingFree: req.StagingFree,
	})
	if err != nil {
		return finish(err)
	}

	if err := confirmLineage(ctx, db, &req); err != nil {
		return finish(err)
	}

	// Недописанное прошлой задачей, убитой посреди заливки (v1.22): других
	// задач этой базы сейчас нет (инв. 22), значит, всё временное в её
	// каталоге — брошенное.
	sweepPartials(ctx, req.Storage, naming.SourceDir(req.SourceRef), req.StorageCreds)

	res.PointID = uuid.NewString()
	key, err := naming.ArtifactKey(req.NamingTemplate, naming.Fields{
		Base:     req.SourceName,
		Host:     hostOf(req.Coordinate),
		Engine:   req.Engine,
		Class:    req.Method.Manifest().ClassType,
		Policy:   req.PolicyName,
		NativeID: req.SourceRef,
		PointID:  res.PointID,
		At:       started,
		Translit: req.Translit,
	})
	if err != nil {
		return finish(err)
	}
	res.Key = key

	var dek, wrappedDEK []byte
	if req.Encrypt {
		if dek, wrappedDEK, err = kr.NewDEK(); err != nil {
			return finish(err)
		}
	}

	tempPath := ""
	if pre.Transport == TransportStaging {
		tempPath = filepath.Join(req.StagingDir, res.PointID+".staging")
	}
	// Инв. 23: временное убирается всегда — на аварийном пути и при отмене
	// (контекст задачи к этому моменту может быть уже мёртв, поэтому
	// WithoutCancel). Оставшийся мусор в temp — не повод терять результат
	// задачи, поэтому ошибки уборки не поднимаются наверх.
	defer func() {
		_ = req.Method.Cleanup(context.WithoutCancel(ctx), tempPath)
		if tempPath != "" {
			_ = os.Remove(tempPath)
		}
	}()

	// Ход: потоком — к оценке стратегии; через staging фазы выставляет
	// stageToDestination (файл пишет СУБД, байты видны только при заливке).
	if pre.Transport == TransportStream {
		req.Meter.Phase(PhaseCopy, pre.Estimate.FinalBytes)
	}
	size, sum, err := produceAndStore(ctx, req, pre.Transport, key, tempPath, dek)
	if err != nil {
		// Недописанный артефакт под настоящим ключом опаснее его отсутствия:
		// на не-immutable назначении убираем сразу, на WORM — нельзя, но он
		// безвреден: без meta.yml в каталог не попадёт.
		if !req.Storage.Manifest().IsImmutable {
			_ = req.Storage.Delete(context.WithoutCancel(ctx), key, req.StorageCreds)
		}
		return finish(err)
	}
	res.Size, res.Hash = size, sum

	meta := Meta{
		PointID: res.PointID,
		Source: MetaSource{
			NativeID:      req.SourceRef,
			Name:          req.SourceName,
			Engine:        req.Engine,
			Lineage:       req.Lineage,
			Coordinate:    req.Coordinate,
			DataCategory:  req.DataCategory,
			Configuration: req.SourceConfiguration,
		},
		Backup: MetaBackup{
			Class:      req.Method.Manifest().ClassType,
			CreatedAt:  started,
			SizeBytes:  size,
			HashSHA256: sum,
			Method:     req.MethodName,
			Encrypted:  req.Encrypt,
		},
		TaskID: res.TaskID,
		Policy: MetaPolicy{ID: req.PolicyID, Version: req.PolicyVersion},
	}
	// Срок блокировки — из назначения, а не из надежды: если приёмник умеет
	// сказать, до какого числа объект не удалить, точка это запоминает.
	if reporter, ok := req.Storage.(sdk.LockReporter); ok {
		if mode, until, locked := reporter.LockInfo(started); locked {
			meta.Backup.Immutable = true
			meta.Backup.LockMode = mode
			meta.Backup.RetainUntil = &until
		}
	}
	// Как снята копия: файловым базам 1С «тихий» снимок недоступен, и через
	// год по meta.yml видно, ждать ли реиндексации после восстановления.
	if reporter, ok := req.Method.(sdk.SnapshotReporter); ok {
		facts := reporter.SnapshotFacts()
		if facts.Mode != "" {
			meta.Backup.Snapshot = &MetaSnapshot{
				Mode:   facts.Mode,
				Paused: facts.Paused,
				InUse:  facts.InUse,
				Note:   snapshotNote(facts),
			}
			res.SnapshotMode, res.SnapshotPaused, res.SnapshotInUse = facts.Mode, facts.Paused, facts.InUse
		}
	}
	rawMeta, err := meta.Marshal()
	if err != nil {
		return finish(err)
	}
	// Вот он, маркер завершённости. Всё, что до этой строки, — ещё не точка.
	if _, err := req.Storage.Put(ctx, naming.MetaKey(key), bytes.NewReader(rawMeta), req.StorageCreds); err != nil {
		return finish(fmt.Errorf("записать meta.yml: %w", err))
	}

	if err := recordPoint(ctx, db, kr, res, req, wrappedDEK); err != nil {
		return finish(err)
	}

	// Линия этой задачи — по версии её политики, прежние линии — по своим
	// схемам (§5.4, v1.21): смена политики не ретроактивна.
	if err := RecalculateKeepFlags(ctx, db, req.SourceRef, req.PolicyID, req.PolicyVersion,
		req.GFS, orUTC(req.Timezone)); err != nil {
		return finish(err)
	}

	return finish(nil)
}

// ErrLineageChanged — на координате источника другая родословная.
var ErrLineageChanged = errors.New("на координате источника другая родословная")

// confirmLineage сверяет родословную базы перед копией — у тех методов,
// которые её дают (MSSQL: family_guid).
//
// На обнаружении кред бэкапа ещё нет, и MSSQL-база заводится самореферентной
// (scan/cycle.go). Первая задача — первый момент, когда до СУБД можно
// дотянуться: она и записывает родословную в отпечаток источника.
//
// Если отпечаток уже есть и не совпал — базу на этой координате затёрли
// восстановлением мимо Архикона. Снимать её копию под идентичностью прежнего
// источника нельзя: точки разных линий смешались бы (инв. 2, 7). Задача
// отказывает, governance-алерт громкий (design-doc §0, дерево распознавания);
// решение — за оператором (инв. 12).
//
// Не прочиталась родословная — копию не блокируем: это подтверждающий
// сигнал, а не условие бэкапа (иерархия доверия §6.2).
func confirmLineage(ctx context.Context, db *sql.DB, req *BackupRequest) error {
	if !req.Method.Manifest().ProvidesLineage {
		return nil
	}
	lineage, err := req.Method.ReadLineage(ctx, req.Conn)
	if err != nil || lineage == "" {
		return nil
	}

	var stored sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT lineage_fingerprint FROM R_Sources WHERE native_id = ?`, req.SourceRef).Scan(&stored); err != nil {
		return fmt.Errorf("прочитать отпечаток источника %s: %w", req.SourceRef, err)
	}
	switch {
	case !stored.Valid || stored.String == "":
		if _, err := db.ExecContext(ctx,
			`UPDATE R_Sources SET lineage_fingerprint = ? WHERE native_id = ? AND lineage_fingerprint IS NULL`,
			lineage, req.SourceRef); err != nil {
			return fmt.Errorf("записать родословную источника %s: %w", req.SourceRef, err)
		}
		req.Lineage = lineage
		return nil
	case strings.EqualFold(stored.String, lineage):
		req.Lineage = lineage
		return nil
	default:
		_ = Raise(ctx, db, Alert{
			Class:    sdk.ClassGovernance,
			Type:     AlertOverwriteDetected,
			Severity: sdk.SeverityHigh,
			SourceID: req.SourceRef,
			Payload: map[string]any{
				"координата":    req.Coordinate,
				"была_линия":    stored.String,
				"на_координате": lineage,
				"что_произошло": "база затёрта восстановлением мимо Архикона; копия не снималась",
			},
		})
		return fmt.Errorf("%w: помним %s, на сервере %s — копию не снимаем, решение за оператором",
			ErrLineageChanged, stored.String, lineage)
	}
}

// produceAndStore связывает стратегию и назначение, не давая им узнать друг о
// друге. Возвращает размер и хеш того, что легло на назначение: именно этим
// размером потом оперирует shallow-проверка целостности.
func produceAndStore(
	ctx context.Context, req BackupRequest, transport TransportMode,
	key, tempPath string, dek []byte,
) (int64, string, error) {
	if transport == TransportStream {
		return streamToDestination(ctx, req, key, dek)
	}
	return stageToDestination(ctx, req, key, tempPath, dek)
}

// streamToDestination — ядро-дирижёр: стратегия пишет в Writer, данные текут
// в put без приземления на диск (§9.2 мастера).
func streamToDestination(ctx context.Context, req BackupRequest, key string, dek []byte) (int64, string, error) {
	pr, pw := io.Pipe()

	type putResult struct {
		size int64
		err  error
	}
	done := make(chan putResult, 1)
	go func() {
		size, err := req.Storage.Put(ctx, key, pr, req.StorageCreds)
		// Закрываем с ошибкой, чтобы упавший put остановил и стратегию:
		// иначе она будет писать в трубу, из которой уже никто не читает.
		_ = pr.CloseWithError(err)
		done <- putResult{size: size, err: err}
	}()

	hasher := sha256.New()
	writeErr := func() error {
		sink, closeSink, err := encryptingSink(req.Meter.Writer(io.MultiWriter(pw, hasher)), dek)
		if err != nil {
			return err
		}
		if _, err := req.Method.Produce(ctx, req.Conn, sdk.ProduceTarget{Writer: sink}); err != nil {
			return fmt.Errorf("снять копию: %w", err)
		}
		// Закрытие шифрующего слоя дописывает финальный чанк — без него
		// артефакт считается оборванным.
		return closeSink()
	}()

	_ = pw.CloseWithError(writeErr)
	put := <-done

	if writeErr != nil {
		return 0, "", writeErr
	}
	if put.err != nil {
		return 0, "", fmt.Errorf("записать артефакт: %w", put.err)
	}
	return put.size, hex.EncodeToString(hasher.Sum(nil)), nil
}

// stageToDestination — путь для методов, не умеющих в поток (BACKUP DATABASE
// пишет только в файл). Копия сначала ложится в temp, потом уезжает целиком.
func stageToDestination(
	ctx context.Context, req BackupRequest, key, tempPath string, dek []byte,
) (int64, string, error) {
	if err := os.MkdirAll(filepath.Dir(tempPath), 0o750); err != nil {
		return 0, "", fmt.Errorf("создать каталог staging: %w", err)
	}
	req.Meter.Phase(PhaseProduce, 0)
	if _, err := req.Method.Produce(ctx, req.Conn, sdk.ProduceTarget{LocalPath: tempPath}); err != nil {
		return 0, "", fmt.Errorf("снять копию: %w", err)
	}

	staged, err := os.Open(tempPath)
	if err != nil {
		return 0, "", fmt.Errorf("прочитать снятую копию: %w", err)
	}
	defer func() { _ = staged.Close() }()
	if info, err := staged.Stat(); err == nil {
		req.Meter.Phase(PhaseUpload, info.Size())
	}

	// Шифруем и хешируем на лету по дороге в назначение: второй прогон по
	// терабайту ради хеша никому не нужен.
	pr, pw := io.Pipe()
	hasher := sha256.New()
	go func() {
		sink, closeSink, err := encryptingSink(io.MultiWriter(pw, hasher), dek)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(sink, req.Meter.Reader(staged)); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.CloseWithError(closeSink())
	}()

	size, err := req.Storage.Put(ctx, key, pr, req.StorageCreds)
	if err != nil {
		_ = pr.CloseWithError(err)
		return 0, "", fmt.Errorf("записать артефакт: %w", err)
	}
	return size, hex.EncodeToString(hasher.Sum(nil)), nil
}

// encryptingSink надевает шифрующий слой, если задача шифруется.
// Возвращает writer и функцию завершения: у шифрующего слоя закрытие
// обязательно, у открытого — ничего не делает.
func encryptingSink(dst io.Writer, dek []byte) (io.Writer, func() error, error) {
	if len(dek) == 0 {
		return dst, func() error { return nil }, nil
	}
	sealed, err := crypto.SealWriter(dst, dek)
	if err != nil {
		return nil, nil, err
	}
	return sealed, sealed.Close, nil
}

func openTask(ctx context.Context, db *sql.DB, taskID string, req BackupRequest) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status, started_by)
		 VALUES (?,?,?,?,'RUNNING',?)`,
		taskID, req.SourceRef, req.PolicyID, req.PolicyVersion, orDefaultStarter(req.StartedBy))
	if err != nil {
		// Уникальный частичный индекс по RUNNING и есть семафор: гонку
		// разрешает база, а не согласие горутин.
		return fmt.Errorf("%w: %v", ErrTaskAlreadyRunning, err)
	}
	return nil
}

func closeTask(ctx context.Context, db *sql.DB, taskID, status, pointID, stepLog string) error {
	// Контекст мог отмениться вместе с задачей, но закрыть её нужно всё равно:
	// иначе семафор источника останется занятым до перезапуска.
	ctx = context.WithoutCancel(ctx)
	var point any
	if pointID != "" {
		point = pointID
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE D_BackupTasks
		    SET status = ?, end_time = CURRENT_TIMESTAMP, created_point_ref = ?, step_log = ?
		  WHERE id = ?`, status, point, nullIfEmpty(stepLog), taskID); err != nil {
		return fmt.Errorf("закрыть задачу %s: %w", taskID, err)
	}
	return nil
}

// recordPoint заносит точку и её ключ одной транзакцией.
//
// Порядок внутри задан внешним ключом: ключ ссылается на точку, значит точка
// первой. Транзакция — потому что по отдельности оба исхода плохи: точка без
// ключа значится в каталоге, но не расшифровывается; ключ без точки — мусор
// в регистре секретов.
func recordPoint(
	ctx context.Context, db *sql.DB, kr Keyring, res BackupResult, req BackupRequest, wrappedDEK []byte,
) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("начать транзакцию точки %s: %w", res.PointID, err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertPoint(ctx, tx, res, req); err != nil {
		return err
	}
	if req.Encrypt {
		if err := kr.SavePointKeyWith(ctx, tx, res.PointID, wrappedDEK); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("зафиксировать точку %s: %w", res.PointID, err)
	}
	return nil
}

func insertPoint(ctx context.Context, db crypto.Execer, res BackupResult, req BackupRequest) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO R_RecoveryPoints
		 (id, source_ref, task_ref, class_type, destination_ref, artifact_key,
		  artifact_hash, artifact_size, trust_status, artifact_state, meta_yml_written,
		  snapshot_mode, snapshot_paused, snapshot_in_use)
		 VALUES (?,?,?,?,?,?,?,?, 'UNCONFIRMED', 'ALIVE', 1, ?,?,?)`,
		res.PointID, req.SourceRef, res.TaskID, req.Method.Manifest().ClassType,
		req.DestinationID, res.Key, res.Hash, res.Size,
		nullIfEmpty(res.SnapshotMode), res.SnapshotPaused, res.SnapshotInUse)
	if err != nil {
		return fmt.Errorf("создать точку %s: %w", res.PointID, err)
	}
	return nil
}

// hostOf вытаскивает хост из координаты для человеческой части имени.
// Ошибиться здесь безопасно: имя — ярлык, правда в meta.yml.
func hostOf(coordinate string) string {
	for i, r := range coordinate {
		if r == ':' || r == '/' || r == '\\' {
			return coordinate[:i]
		}
	}
	return coordinate
}

func orUTC(tz string) string {
	if tz == "" {
		return "UTC"
	}
	return tz
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Кто запустил задачу (v1.14).
const (
	StartedBySchedule = "schedule"
	StartedByOperator = "operator"
)

func orDefaultStarter(s string) string {
	if s == "" {
		return StartedBySchedule
	}
	return s
}

// SnapFacts — то же, что sdk.SnapFacts, но для тех, кто читает факты из БД
// (API каталога): без зависимости от пакета стратегий.
type SnapFacts = sdk.SnapFacts

// SnapshotNote — словами, что значит этот снимок при восстановлении.
func SnapshotNote(f SnapFacts) string { return snapshotNote(f) }

// snapshotNote — словами, что значит этот снимок при восстановлении. Одна
// строка: читают её не разработчики, а дежурный в 4 утра.
func snapshotNote(f sdk.SnapFacts) string {
	if f.Paused {
		return "запись 1С останавливалась на время снимка: восстановление не потребует реиндексации"
	}
	if f.InUse {
		return "снимок тома без паузы записи, база была открыта: после восстановления 1С может предложить тестирование и исправление"
	}
	return "снимок тома без паузы записи, база была закрыта: данные согласованы, реиндексация не ожидается"
}
