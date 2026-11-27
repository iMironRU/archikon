package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"

	"github.com/archikon/archikon/internal/fsutil"
	"github.com/archikon/archikon/pkg/sdk"
)

// MethodResolver подбирает реализацию под движок источника и класс метода
// из политики. Ядро не знает, какие реализации существуют (§8.5).
type MethodResolver func(engine, methodClass string) (sdk.MethodStrategy, string, error)

// ConnectionResolver собирает подключение к источнику вместе с кредами.
// Секреты достаёт вызывающий: планировщику они не нужны в открытом виде
// дольше одной задачи.
type ConnectionResolver func(ctx context.Context, src ProtectedSource) (sdk.ConnectionInfo, error)

// ProtectedSource — источник под защитой вместе с активной версией политики.
type ProtectedSource struct {
	NativeID     string
	Name         string
	Engine       string
	Status       string
	Coordinate   string
	Lineage      string
	DataCategory string
	// Configuration — конфигурация файловой базы (v1.37); пусто у SQL-баз.
	Configuration string

	PolicyID       string
	PolicyVersion  int
	PolicyName     string
	MethodClass    string
	CronSchedule   string
	Timezone       string
	GFS            GFS
	NamingTemplate string
	Encrypt        bool
	Destinations   []string
	// MaxParallel — предел одновременных копий этой политики (v1.45).
	MaxParallel int

	LastSuccessAt sql.NullTime
	// LastFailureAt — конец последней упавшей задачи по расписанию (v1.19):
	// повтор после отказа — не раньше чем через ScheduleRetry.
	LastFailureAt sql.NullTime
	PolicyCreated time.Time
	// ProtectedSince — когда источник взяли под защиту (v1.30); у взятых до
	// v1.30 пусто.
	ProtectedSince sql.NullTime
}

// noCopyAnchor — точка отсчёта, пока удачной копии нет: позднейшее из
// создания версии политики и взятия под защиту (v1.30). Версия новее —
// слот по новому расписанию не раньше её появления; политика старая —
// не раньше, чем базу назначили на неё.
func (src ProtectedSource) noCopyAnchor() time.Time {
	if src.ProtectedSince.Valid && src.ProtectedSince.Time.After(src.PolicyCreated) {
		return src.ProtectedSince.Time
	}
	return src.PolicyCreated
}

// ScheduleRetry — пауза перед повтором после упавшей задачи по расписанию
// (v1.19). Без неё просроченный слот повторялся бы на каждом тике: упавшая
// задача и алерт раз в минуту, пока не починят.
const ScheduleRetry = time.Hour

// Scheduler — периодический тик: снять что положено, вычистить что истекло,
// пожаловаться на то, чего нет.
type Scheduler struct {
	DB           *sql.DB
	Keyring      Keyring
	Destinations Destinations
	Methods      MethodResolver
	Connections  ConnectionResolver
	StagingDir   string

	// RPO — через сколько без успешной копии поднимать алерт. Проверка идёт
	// по состоянию, а не по событию (§11.5): она ловит и тишину — сломанное
	// расписание, снятую политику, лежавший инстанс.
	RPO time.Duration

	// Progress — ход идущих копий для оператора (v1.12). Пусто — не ведётся.
	Progress *Progress

	// Lane — полоса задач: копии и deep-проверки, по расписанию и по
	// требованию, идут по одной (v1.9). Общая с Verifier.Lane. Пусто — без
	// полосы (тесты).
	Lane *sync.Mutex

	// Gate — полоса копий с учётом предела политики (v1.45). Пусто — полоса
	// из одного места (тесты и старые вызовы).
	Gate *Gate

	// Now подменяется в тестах; в бою — time.Now.
	Now func() time.Time
}

// ErrNotProtected — у источника нет действующей версии политики: снимать
// нечем и некуда.
var ErrNotProtected = errors.New("источник не под защитой")

// ErrSourceNotReady — источник не в статусе OK: пропал, вытеснен, распознан
// как копия. Бэкапить нечего — и по требованию тоже.
var ErrSourceNotReady = errors.New("источник не готов к копии")

// TickReport — что случилось за проход.
type TickReport struct {
	Started []string // источники, по которым запущены задачи
	Skipped []string // заняты семафором или не подошло время
	// Waiting — почему задача ждёт: предел политики или занятый сервер СУБД.
	Waiting   []WaitReason
	Failed    map[string]error
	Rotation  SweepReport
	RPOAlerts []string
}

// DefaultRPO — двое суток без копии уже стоит объяснить.
const DefaultRPO = 48 * time.Hour

// Tick — один проход планировщика.
//
// Задачи запускаются последовательно: параллельная заливка нескольких баз
// делит один канал и одно место на назначении, а семафор всё равно разрешает
// по одной задаче на источник (инв. 22).
//
// TODO(открытый вопрос, мастер §15): оркестрация — по одной или параллельно,
// backup window.
func (s *Scheduler) Tick(ctx context.Context) (TickReport, error) {
	report := TickReport{Failed: map[string]error{}}
	now := s.now()

	sources, err := LoadProtectedSources(ctx, s.DB)
	if err != nil {
		return report, err
	}

	// Алерт на отсутствие, а не только на падение (§11.5). Проверяем до копий,
	// а не после: такт может идти часами (27 баз), и тогда проверка тишины
	// доходит до конца последней — то есть «ни разу», если службу перезапустили.
	// Ровно это и случилось на стенде: восемь дней без копий и ни одного алерта.
	rpoAlerts, err := s.checkRPO(ctx, sources, now)
	if err != nil {
		return report, err
	}
	report.RPOAlerts = rpoAlerts

	for _, src := range sources {
		// Автопауза: пока источник не OK, бэкапить нечего и незачем.
		// Про причину (пропал, degraded) сообщает сканер — планировщик молчит,
		// чтобы не удваивать шум.
		if src.Status != "OK" {
			report.Skipped = append(report.Skipped, src.NativeID)
			continue
		}

		due, err := IsDue(src, now)
		if err != nil {
			report.Failed[src.NativeID] = err
			continue
		}
		if !due {
			report.Skipped = append(report.Skipped, src.NativeID)
			continue
		}

		// Предел политики и правило «один экземпляр СУБД — одна копия» (v1.45).
		// Это не ошибка: задача остаётся на следующий проход, а причина видна.
		if ok, why, err := s.canStart(ctx, src); err != nil {
			report.Failed[src.NativeID] = err
			continue
		} else if !ok {
			report.Waiting = append(report.Waiting, WaitReason{SourceID: src.NativeID, Reason: why})
			report.Skipped = append(report.Skipped, src.NativeID)
			continue
		}

		if err := s.runOne(ctx, src, ""); err != nil {
			if errors.Is(err, ErrTaskAlreadyRunning) {
				// Предыдущая задача ещё идёт — это норма для долгой базы,
				// а не повод для алерта.
				report.Skipped = append(report.Skipped, src.NativeID)
				continue
			}
			report.Failed[src.NativeID] = err
			continue
		}
		report.Started = append(report.Started, src.NativeID)
	}

	// Ротация удаляет артефакты — тоже по полосе: иначе проверка по требованию
	// могла бы читать точку, которую ротация в этот момент вычищает, и
	// понизила бы её как испорченную (v1.9).
	unlock, err := s.takeLane(ctx)
	if err != nil {
		return report, err
	}
	sweep, err := Sweep(ctx, s.DB, s.Destinations)
	unlock()
	if err != nil {
		return report, err
	}
	report.Rotation = sweep

	// Сводка ротации раз в сутки и сбои удаления (v1.28).
	if err := RaiseRotationAlerts(ctx, s.DB, sweep, now); err != nil {
		return report, err
	}

	return report, nil
}

// RunNow снимает копию источника вне расписания — задача по требованию
// оператора (v1.9). Ждёт полосу задач, затем перечитывает источник: пока
// запрос стоял в очереди, политику могли сменить, а источник — потерять.
func (s *Scheduler) RunNow(ctx context.Context, sourceID, taskID string) error {
	src, err := LoadProtectedSource(ctx, s.DB, sourceID)
	if err != nil {
		return err
	}
	if src.Status != "OK" {
		return fmt.Errorf("%w: статус %s", ErrSourceNotReady, src.Status)
	}
	unlock, err := s.takeSlot(ctx, src)
	if err != nil {
		return err
	}
	defer unlock()

	// Ручной запуск тоже не должен ставить вторую копию на тот же экземпляр
	// СУБД: оператору нужен результат, а не очередь внутри SQL Server.
	if host := hostOf(src.Coordinate); host != "" && src.Engine != "" && src.Engine != "NONE" {
		if busy, err := s.serverBusy(ctx, src.NativeID, host); err != nil {
			return err
		} else if busy {
			if by := s.busySourceRef(ctx, src.NativeID, host); by != "" {
				return fmt.Errorf("%w: сейчас идёт копия %s", ErrServerBusy, by)
			}
			return ErrServerBusy
		}
	}
	return s.runLocked(ctx, src, taskID, StartedByOperator)
}

func (s *Scheduler) runOne(ctx context.Context, src ProtectedSource, taskID string) error {
	unlock, err := s.takeSlot(ctx, src)
	if err != nil {
		return err
	}
	defer unlock()
	return s.runLocked(ctx, src, taskID, StartedBySchedule)
}

// takeSlot — место в полосе копий по пределу политики источника.
func (s *Scheduler) takeSlot(ctx context.Context, src ProtectedSource) (func(), error) {
	if s.Gate == nil {
		return s.takeLane(ctx)
	}
	return s.Gate.Acquire(ctx, capacityOf(src))
}

// takeLane занимает полосу задач. Пока ждали, демон могли остановить — тогда
// задачу не начинаем.
func (s *Scheduler) takeLane(ctx context.Context) (func(), error) {
	return takeLane(ctx, s.Lane)
}

func takeLane(ctx context.Context, lane *sync.Mutex) (func(), error) {
	if lane == nil {
		return func() {}, ctx.Err()
	}
	lane.Lock()
	if err := ctx.Err(); err != nil {
		lane.Unlock()
		return nil, err
	}
	return lane.Unlock, nil
}

func (s *Scheduler) runLocked(ctx context.Context, src ProtectedSource, taskID, startedBy string) error {
	// Номер задачи — заранее: под ним оператор видит ход (v1.12).
	if taskID == "" {
		taskID = uuid.NewString()
	}
	meter := s.Progress.Start(taskID)
	defer s.Progress.Finish(taskID)

	if len(src.Destinations) == 0 {
		return fmt.Errorf("у политики %s нет назначений", src.PolicyID)
	}
	// MVP: первое назначение политики. Несколько назначений — это несколько
	// точек на одну задачу, отдельное решение по модели.
	destinationID := src.Destinations[0]

	storage, storageCreds, err := s.Destinations.For(ctx, destinationID)
	if err != nil {
		return err
	}
	method, methodName, err := s.Methods(src.Engine, src.MethodClass)
	if err != nil {
		return err
	}
	conn, err := s.Connections(ctx, src)
	if err != nil {
		return err
	}

	stagingFree, _, err := fsutil.Free(s.StagingDir)
	if err != nil {
		return fmt.Errorf("узнать место под staging: %w", err)
	}

	_, err = RunBackup(ctx, s.DB, s.Keyring, BackupRequest{
		TaskID:              taskID,
		Meter:               meter,
		StartedBy:           startedBy,
		SourceRef:           src.NativeID,
		SourceName:          src.Name,
		SourceConfiguration: src.Configuration,
		Engine:              src.Engine,
		Lineage:             src.Lineage,
		Coordinate:          src.Coordinate,
		DataCategory:        src.DataCategory,
		PolicyID:            src.PolicyID,
		PolicyVersion:       src.PolicyVersion,
		PolicyName:          src.PolicyName,
		MethodName:          methodName,
		Method:              method,
		Storage:             storage,
		Conn:                conn,
		DestinationID:       destinationID,
		StorageCreds:        storageCreds,
		NamingTemplate:      src.NamingTemplate,
		StagingDir:          s.StagingDir,
		StagingFree:         stagingFree,
		GFS:                 src.GFS,
		Timezone:            src.Timezone,
		Encrypt:             src.Encrypt,
	})
	if err != nil {
		if errors.Is(err, ErrTaskAlreadyRunning) {
			return err
		}
		alertType := AlertBackupFailed
		if errors.Is(err, ErrNoSpaceAtDest) || errors.Is(err, ErrNoSpaceForStaging) ||
			errors.Is(err, ErrSourceUnavailable) {
			alertType = AlertPreflightRefused
		}
		// Сводка по причине (v1.37): упала СУБД — не бэкапится тридцать баз, и
		// тридцать одинаковых сообщений дежурный пролистывает. Причина у них
		// одна; в алерте — список баз, а база с собственной ошибкой останется
		// отдельным алертом (её причина ни с чьей не совпала).
		_, _ = RaiseGrouped(ctx, s.DB, Alert{
			Class:    sdk.ClassOperational,
			Type:     alertType,
			Severity: sdk.SeverityHigh,
			SourceID: src.NativeID,
			Payload: map[string]any{
				"reason": err.Error(), "policy": src.PolicyID, "group": err.Error(),
			},
		}, src.Name, GroupWindow)
		return err
	}
	return nil
}

// checkRPO ловит тишину: копии нет, а должна быть.
func (s *Scheduler) checkRPO(ctx context.Context, sources []ProtectedSource, now time.Time) ([]string, error) {
	threshold := s.RPO
	if threshold <= 0 {
		threshold = DefaultRPO
	}
	// Порог можно задать в интерфейсе: у разных контор разное «давно». Читаем
	// на каждом проходе, а не один раз на старте — иначе смена настройки ждала
	// бы перезапуска службы, то есть следующего LOCKED.
	if hours, err := RPOHoursFromSettings(ctx, s.DB); err == nil && hours > 0 {
		threshold = time.Duration(hours) * time.Hour
	}

	var raised []string
	for _, src := range sources {
		// Без копий — отсчёт от взятия под защиту (v1.30): только что
		// назначенная база не «просрочена», даже если политика старая.
		last := src.noCopyAnchor()
		if src.LastSuccessAt.Valid {
			last = src.LastSuccessAt.Time
		}
		age := now.Sub(last)
		if age < threshold {
			continue
		}

		// Гасить нельзя одним фактом наличия алерта: пока не бэкапится,
		// напоминать надо — но раз в сутки, а не каждый тик.
		if err := RaiseOnce(ctx, s.DB, Alert{
			Class:    sdk.ClassOperational,
			Type:     AlertNoBackupForDays,
			Severity: sdk.SeverityHigh,
			SourceID: src.NativeID,
			Payload: map[string]any{
				"часов_без_копии": int(age.Hours()),
				"статус":          src.Status,
				"была_ли_копия":   src.LastSuccessAt.Valid,
			},
		}, 24*time.Hour); err != nil {
			return raised, err
		}
		raised = append(raised, src.NativeID)
	}
	return raised, nil
}

// SettingRPOHours — ключ настройки «сколько часов без копии считать тишиной».
const SettingRPOHours = "rpo_hours"

// RPOHoursFromSettings читает порог из настроек инстанса. Нет настройки — 0,
// и работает значение по умолчанию.
func RPOHoursFromSettings(ctx context.Context, db *sql.DB) (int, error) {
	var raw string
	err := db.QueryRowContext(ctx,
		`SELECT value FROM R_InstanceSettings WHERE key = ?`, SettingRPOHours).Scan(&raw)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	hours := 0
	if _, err := fmt.Sscanf(strings.TrimSpace(strings.Trim(raw, `"`)), "%d", &hours); err != nil {
		return 0, nil
	}
	return hours, nil
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// IsDue — пора ли снимать копию.
//
// Точка отсчёта — последняя успешная копия; если её не было, то момент, когда
// источник взяли под защиту. Пропущенные за простой инстанса слоты не
// отрабатываются пачкой: копия одна, и она свежая — вчерашние слоты уже
// бессмысленны.
func IsDue(src ProtectedSource, now time.Time) (bool, error) {
	next, err := NextRun(src)
	if err != nil {
		return false, err
	}
	return !next.After(now), nil
}

// NextRun — ближайший слот расписания после последней удачной копии (или
// после взятия под защиту), в часовом поясе политики. Слот в прошлом значит
// «копия просрочена, снимется на ближайшем тике». Упала задача по расписанию
// после последней удачной — не раньше чем через ScheduleRetry (v1.19).
func NextRun(src ProtectedSource) (time.Time, error) {
	anchor := src.noCopyAnchor()
	if src.LastSuccessAt.Valid {
		anchor = src.LastSuccessAt.Time
	}
	next, err := NextSlot(src.CronSchedule, src.Timezone, anchor)
	if err != nil {
		return next, err
	}
	if src.LastFailureAt.Valid && src.LastFailureAt.Time.After(anchor) {
		if retry := src.LastFailureAt.Time.Add(ScheduleRetry); retry.After(next) {
			return retry, nil
		}
	}
	return next, nil
}

// NextSlot — первый слот расписания после after, в поясе политики. Им же
// API показывает «ближайшая копия» у политики (v1.13): разбор cron один на
// планировщик и экран.
func NextSlot(cronExpr, timezone string, after time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(orUTC(timezone))
	if err != nil {
		return time.Time{}, fmt.Errorf("часовой пояс политики %q: %w", timezone, err)
	}
	schedule, err := cron.ParseStandard(cronExpr)
	if err != nil {
		return time.Time{}, fmt.Errorf("расписание политики %q: %w", cronExpr, err)
	}
	return schedule.Next(after.In(loc)), nil
}

// ValidateSchedule — разбирается ли расписание и известен ли пояс. Зовётся
// при настройке политики: кривой cron иначе всплыл бы ошибкой каждого тика
// (v1.10).
func ValidateSchedule(cronExpr, timezone string) error {
	if _, err := time.LoadLocation(orUTC(timezone)); err != nil {
		return fmt.Errorf("часовой пояс %q: %w", timezone, err)
	}
	if _, err := cron.ParseStandard(cronExpr); err != nil {
		return fmt.Errorf("расписание %q: %w", cronExpr, err)
	}
	return nil
}

// ValidateRetention — пригодна ли схема хранения (v1.10). Своя схема — без
// отрицательных чисел и хотя бы с одним дневным слотом: иначе свежая копия
// не попала бы ни в один слот и истекла бы на ближайшей ротации.
//
// Строже, чем retentionOf, нарочно: та читает уже сохранённые политики, и
// отказ там остановил бы бэкап всех источников.
func ValidateRetention(preset string, raw json.RawMessage) error {
	gfs, err := retentionOf(preset, string(raw))
	if err != nil {
		return err
	}
	if gfs.Daily < 0 || gfs.Weekly < 0 || gfs.Monthly < 0 {
		return fmt.Errorf("схема хранения %d-%d-%d: отрицательных слотов не бывает", gfs.Daily, gfs.Weekly, gfs.Monthly)
	}
	if gfs.Daily < 1 {
		return fmt.Errorf("схема хранения %d-%d-%d: нужен хотя бы один дневной слот — иначе свежая копия сразу истечёт",
			gfs.Daily, gfs.Weekly, gfs.Monthly)
	}
	return nil
}

// LoadProtectedSource — один источник с активной версией политики.
func LoadProtectedSource(ctx context.Context, db *sql.DB, sourceID string) (ProtectedSource, error) {
	sources, err := loadProtected(ctx, db, ` AND s.native_id = ?`, sourceID)
	if err != nil {
		return ProtectedSource{}, err
	}
	if len(sources) == 0 {
		return ProtectedSource{}, fmt.Errorf("%w: %s", ErrNotProtected, sourceID)
	}
	return sources[0], nil
}

// LoadProtectedSources собирает источники с активной версией политики.
func LoadProtectedSources(ctx context.Context, db *sql.DB) ([]ProtectedSource, error) {
	return loadProtected(ctx, db, "")
}

func loadProtected(ctx context.Context, db *sql.DB, filter string, args ...any) ([]ProtectedSource, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT s.native_id, s.name, s.engine, s.status, s.normalized_coordinate,
		        COALESCE(s.lineage_fingerprint, s.native_id), s.data_category,
		        TRIM(COALESCE(s.config_name, '') || ' ' || COALESCE(s.config_version, '')),
		        p.id, p.version, p.name, p.method_class, p.cron_schedule, p.timezone,
		        p.retention_preset, p.retention_gfs, p.naming_template,
		        p.encryption_enabled, p.destinations_json, p.created_at, s.protected_since,
		        COALESCE(p.max_parallel, 1),
		        (SELECT MAX(t.end_time) FROM D_BackupTasks t
		          WHERE t.source_ref = s.native_id AND t.status = 'SUCCESS'),
		        (SELECT MAX(t.end_time) FROM D_BackupTasks t
		          WHERE t.source_ref = s.native_id AND t.status = 'FAILED' AND t.started_by = 'schedule')
		   FROM R_Sources s
		   JOIN R_Policies p
		     ON p.id = s.active_policy_id AND p.version = s.active_policy_version
		  WHERE p.is_active = 1`+filter, args...)
	if err != nil {
		return nil, fmt.Errorf("прочитать защищаемые источники: %w", err)
	}
	defer rows.Close()

	var out []ProtectedSource
	for rows.Next() {
		var (
			src        ProtectedSource
			preset     string
			rawGFS     string
			rawDests   string
			encryption int
			// Агрегат MAX() драйвер отдаёт строкой, а не временем: разбираем сами.
			lastSuccess sql.NullString
			lastFailure sql.NullString
		)
		if err := rows.Scan(
			&src.NativeID, &src.Name, &src.Engine, &src.Status, &src.Coordinate,
			&src.Lineage, &src.DataCategory, &src.Configuration,
			&src.PolicyID, &src.PolicyVersion, &src.PolicyName, &src.MethodClass,
			&src.CronSchedule, &src.Timezone, &preset, &rawGFS, &src.NamingTemplate,
			&encryption, &rawDests, &src.PolicyCreated, &src.ProtectedSince,
			&src.MaxParallel, &lastSuccess, &lastFailure,
		); err != nil {
			return nil, fmt.Errorf("разобрать защищаемый источник: %w", err)
		}

		gfs, err := retentionOf(preset, rawGFS)
		if err != nil {
			return nil, fmt.Errorf("источник %s: %w", src.NativeID, err)
		}
		src.GFS = gfs
		src.Encrypt = encryption == 1
		if lastSuccess.Valid {
			at, err := parseSQLiteTime(lastSuccess.String)
			if err != nil {
				return nil, fmt.Errorf("источник %s: %w", src.NativeID, err)
			}
			src.LastSuccessAt = sql.NullTime{Time: at, Valid: true}
		}
		if lastFailure.Valid {
			at, err := parseSQLiteTime(lastFailure.String)
			if err != nil {
				return nil, fmt.Errorf("источник %s: %w", src.NativeID, err)
			}
			src.LastFailureAt = sql.NullTime{Time: at, Valid: true}
		}
		if err := json.Unmarshal([]byte(rawDests), &src.Destinations); err != nil {
			return nil, fmt.Errorf("разобрать назначения политики %s: %w", src.PolicyID, err)
		}
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("прочитать защищаемые источники: %w", err)
	}
	return out, nil
}

// parseSQLiteTime разбирает время, пришедшее из агрегата: драйвер сам
// конвертирует только колонки, у которых объявлен тип.
func parseSQLiteTime(raw string) (time.Time, error) {
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
	} {
		if at, err := time.Parse(layout, raw); err == nil {
			return at.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("не разобрать время %q", raw)
}

// retentionOf: у именованного пресета схема фиксирована, «своя» читается из
// политики. Пресет главнее — иначе схема и её имя могли бы разъехаться.
func retentionOf(preset, rawGFS string) (GFS, error) {
	if preset != "CUSTOM" {
		return PresetByName(preset)
	}
	var gfs GFS
	if err := json.Unmarshal([]byte(rawGFS), &gfs); err != nil {
		return GFS{}, fmt.Errorf("разобрать свою схему retention: %w", err)
	}
	return gfs, nil
}

// RetentionOf — схема хранения версии политики: пресет или своя (для API:
// оценка «хранится до» в каталоге, v1.13).
func RetentionOf(preset, rawGFS string) (GFS, error) { return retentionOf(preset, rawGFS) }
