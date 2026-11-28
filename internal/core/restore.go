package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// Типы событий восстановления (мастер §7). Классифицирует их ЯДРО, а не
// стратегия (инв. 19): дерево опирается на факт «Архикон сам это делал?»,
// который стратегии неизвестен.
const (
	RestoreRollback  = "ROLLBACK"  // та же линия, та же координата
	RestoreRename    = "RENAME"    // та же линия, координата сменилась, старая исчезла
	RestoreFork      = "FORK"      // та же линия, другая координата, сосуществуют
	RestoreOverwrite = "OVERWRITE" // на координате была другая линия — она рвётся
)

// ClassifyInput — факты, по которым ядро определяет, что произошло.
type ClassifyInput struct {
	// PointLineage — родословная линии, из которой восстанавливали.
	PointLineage string
	// LineageOnTarget — что стратегия увидела на цели ПОСЛЕ восстановления.
	LineageOnTarget string
	// LineageBefore — что было на целевой координате ДО. Пусто, если координата
	// свободна или незнакома.
	LineageBefore string
	// SourceCoordinate — координата источника точки на момент восстановления.
	SourceCoordinate string
	// TargetCoordinate — куда восстанавливали.
	TargetCoordinate string
	// SourceStillAlive — исходная база на своей координате жива. Отличает
	// переезд от форка: при переезде старой уже нет.
	SourceStillAlive bool
}

// ClassifyRestore — дерево из §7.
//
// Ключевое различие — та же родословная или другая: оно отделяет продолжение
// линии от её разрыва. Всё остальное лишь уточняет, чем именно продолжение
// оказалось.
func ClassifyRestore(in ClassifyInput) string {
	// На координате была ЧУЖАЯ линия — мы её затёрли. Точки прежнего источника
	// при этом живы и restorable: точка не привязана к координате (инв. 2).
	if in.LineageBefore != "" && in.LineageBefore != in.PointLineage {
		return RestoreOverwrite
	}

	if sameCoordinate(in.SourceCoordinate, in.TargetCoordinate) {
		return RestoreRollback
	}

	// Координата другая. Если оригинал продолжает жить — линий стало две,
	// и это форк, даже когда восстанавливали «просто копию для теста».
	if in.SourceStillAlive {
		return RestoreFork
	}
	return RestoreRename
}

func sameCoordinate(a, b string) bool {
	// Координаты сравниваются в нормализованной форме (инв. 11); нормализацию
	// делает сканер, сюда они приходят уже приведёнными.
	return a == b
}

// RestoreRequest — запрос на восстановление.
type RestoreRequest struct {
	PointID          string
	Initiator        string
	TargetCoordinate string
	TargetDatabase   string
	ReplacementMode  string // SAFE_NEW_INSTANCE | DESTRUCTIVE_OVERWRITE
	IdempotencyKey   string

	// LineageBefore — что лежит на целевой координате сейчас. Заполняет
	// вызывающий: это знание сканера, а не восстановления.
	LineageBefore    string
	SourceStillAlive bool
}

// RestoreResult — документ и то, чем ядро признало событие.
type RestoreResult struct {
	RestoreID      string
	RecognizedType string
	Evidence       sdk.RestoreEvidence
}

var (
	// ErrNotRestorable — точка не прошла verify. Восстанавливать из
	// неподтверждённой копии — это обещание, которого никто не давал (инв. 21).
	ErrNotRestorable = errors.New("точка не восстановима: verify не пройден")
	// ErrOverwriteNotAllowed — затирание требует явного флага режима.
	ErrOverwriteNotAllowed = errors.New("координата занята другой линией: нужен режим DESTRUCTIVE_OVERWRITE")
	// ErrDuplicateRestore — тот же ключ идемпотентности уже использован.
	ErrDuplicateRestore = errors.New("восстановление с таким ключом идемпотентности уже создано")
)

// Restorer — восстановление точки в координату.
type Restorer struct {
	DB           *sql.DB
	Destinations Destinations
	Keys         PointKeys
	Methods      MethodResolver
	Connections  ConnectionResolver
	StagingDir   string
	Now          func() time.Time

	// Progress — ход идущих восстановлений (v1.12). Пусто — не ведётся.
	Progress *Progress
}

// PreparedRestore — восстановление, прошедшее проверки: документ заведён,
// работа ещё не начата.
type PreparedRestore struct {
	ID    string
	point VerifiablePoint
	req   RestoreRequest
}

// Run восстанавливает точку целиком: Prepare, затем Execute.
func (r *Restorer) Run(ctx context.Context, req RestoreRequest) (RestoreResult, error) {
	prepared, err := r.Prepare(ctx, req)
	if err != nil {
		return RestoreResult{}, err
	}
	return r.Execute(ctx, prepared)
}

// Prepare — быстрая часть восстановления: проверки и документ RUNNING.
//
// Restore одношаговый и локальный (инв. 3, 30). Пред-проверки идут до всякой
// работы: неподтверждённая точка и незаявленное затирание — это отказ, а не
// половина восстановленной базы. Поэтому они синхронны, а долгая часть
// (Execute) может идти в фоне (v1.12).
func (r *Restorer) Prepare(ctx context.Context, req RestoreRequest) (PreparedRestore, error) {
	point, err := LoadPoint(ctx, r.DB, req.PointID)
	if err != nil {
		return PreparedRestore{}, err
	}
	if err := r.assertRestorable(ctx, point); err != nil {
		return PreparedRestore{}, err
	}

	// Затирание чужой линии — законный DevOps-кейс, но молча его делать нельзя:
	// у вытесненного источника осиротеют точки (§7).
	foreignLineage := req.LineageBefore != "" && req.LineageBefore != point.SourceRef
	if foreignLineage && req.ReplacementMode != sdk.ModeDestructiveOverwrite {
		return PreparedRestore{}, fmt.Errorf("%w (на координате %s линия %s)",
			ErrOverwriteNotAllowed, req.TargetCoordinate, req.LineageBefore)
	}

	restoreID, err := r.openDocument(ctx, req)
	if err != nil {
		return PreparedRestore{}, err
	}
	return PreparedRestore{ID: restoreID, point: point, req: req}, nil
}

// Execute — долгая часть: восстановление, распознавание события, закрытие
// документа и алерты. Отказ записывается в документ с причиной: в фоне её
// больше некому вернуть (v1.12).
func (r *Restorer) Execute(ctx context.Context, prepared PreparedRestore) (RestoreResult, error) {
	point, req, restoreID := prepared.point, prepared.req, prepared.ID
	res := RestoreResult{RestoreID: restoreID}

	meter := r.Progress.Start(restoreID)
	defer r.Progress.Finish(restoreID)

	evidence, err := r.perform(ctx, point, req, meter)
	if err != nil {
		_ = r.closeDocument(ctx, restoreID, "FAILED", "", err.Error())
		return res, err
	}
	res.Evidence = evidence

	sourceCoordinate, err := r.coordinateOf(ctx, point.SourceRef)
	if err != nil {
		// База восстановлена, не распознано лишь событие: документ не должен
		// остаться «идёт» навсегда.
		_ = r.closeDocument(ctx, restoreID, "SUCCESS", "", "восстановлено, но событие не распознано: "+err.Error())
		return res, err
	}

	res.RecognizedType = ClassifyRestore(ClassifyInput{
		PointLineage:     point.SourceRef,
		LineageOnTarget:  evidence.LineageOnTarget,
		LineageBefore:    req.LineageBefore,
		SourceCoordinate: sourceCoordinate,
		TargetCoordinate: req.TargetCoordinate,
		SourceStillAlive: req.SourceStillAlive,
	})

	if err := r.closeDocument(ctx, restoreID, "SUCCESS", res.RecognizedType, ""); err != nil {
		return res, err
	}
	if err := r.announce(ctx, point, req, res); err != nil {
		return res, err
	}
	return res, nil
}

// assertRestorable спрашивает витрину, а не поля точки: правило восстановимости
// живёт в проекции каталога, и дублировать его здесь значило бы завести второе
// определение (§10.1).
func (r *Restorer) assertRestorable(ctx context.Context, point VerifiablePoint) error {
	var restorable int
	if err := r.DB.QueryRowContext(ctx,
		`SELECT restorable FROM V_Catalog WHERE id = ?`, point.ID).Scan(&restorable); err != nil {
		return fmt.Errorf("прочитать витрину каталога для точки %s: %w", point.ID, err)
	}
	if restorable == 1 {
		return nil
	}

	// Исключение WORM: логически истёкшая точка физически жива, и
	// восстановиться из неё можно — решает фактическое наличие (§9.2).
	//
	// Недоступное назначение здесь не ошибка вызова: точка и так не значится
	// восстановимой, и отвечать надо именно этим, а не деталями транспорта.
	storage, creds, err := r.Destinations.For(ctx, point.DestinationID)
	if err == nil && storage.Manifest().IsImmutable && point.TrustStatus == TrustConfirmed {
		alive, err := storage.CheckIntegrity(ctx, point.Key, point.Size, creds)
		if err == nil && alive {
			return nil
		}
	}
	return fmt.Errorf("%w: точка %s", ErrNotRestorable, point.ID)
}

func (r *Restorer) perform(
	ctx context.Context, point VerifiablePoint, req RestoreRequest, meter *Meter,
) (sdk.RestoreEvidence, error) {
	method, _, err := r.Methods(point.Engine, point.MethodClass)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}

	// Подключение — к ЦЕЛИ, а не к источнику: восстанавливать можно и на
	// другой сервер.
	conn, err := r.Connections(ctx, ProtectedSource{
		NativeID:   point.SourceRef,
		Engine:     point.Engine,
		Coordinate: req.TargetCoordinate,
	})
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}

	verifier := &Verifier{
		DB: r.DB, Destinations: r.Destinations, Keys: r.Keys,
		Methods: r.Methods, Connections: r.Connections, StagingDir: r.StagingDir,
	}
	dir, err := artifactDir(ctx, method, conn, r.StagingDir, method.Manifest().RestoreRequiresFile)
	if err != nil {
		return sdk.RestoreEvidence{}, fmt.Errorf("восстановить точку %s: %w", point.ID, err)
	}
	// Ход: файл сначала читается целиком, потом его применяет СУБД; поток
	// читается и применяется разом (v1.12).
	needFile := method.Manifest().RestoreRequiresFile
	if needFile {
		meter.Phase(PhaseFetch, point.Size)
	} else {
		meter.Phase(PhaseRestore, point.Size)
	}
	artifact, finish, cleanup, err := verifier.materialize(ctx, point, needFile, dir, meter)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}

	if needFile {
		meter.Phase(PhaseApply, 0)
	}
	// Куда класть: у клиент-серверной базы цель — имя базы на сервере, у
	// файловой — каталог. Передавать в метод TargetDatabase для файловой базы
	// значит отдать пустую строку: живой прогон на Linux падал именно на этом
	// («каталог восстановления должен быть абсолютным путём: \"\"»).
	target := req.TargetDatabase
	if strings.TrimSpace(point.Engine) == "" || strings.EqualFold(point.Engine, "NONE") {
		// Файловая база: цель — каталог. Координата нормализована (нижний
		// регистр — для сравнения), а на Linux путь регистрозависим, поэтому
		// реальный путь из target_database важнее. Нет его — берём координату:
		// так приходит запрос от API, когда оператор указал каталог напрямую.
		if strings.TrimSpace(req.TargetDatabase) == "" {
			target = req.TargetCoordinate
		}
	}
	evidence, err := method.Restore(ctx, conn, artifact, target, req.ReplacementMode)
	// Потоковый restore: хеш сходится только после того, как стратегия всё
	// прочитала. Разошёлся — восстановление признаётся проваленным, даже если
	// стратегия о порче не узнала. Стратегиям, которые затирают живое,
	// поэтому положено требовать файл (RestoreRequiresFile): тогда хеш
	// сверен до первой записи в цель.
	if finish != nil {
		if integrityErr := finish(); integrityErr != nil {
			return sdk.RestoreEvidence{}, fmt.Errorf("восстановить точку %s: %w", point.ID, integrityErr)
		}
	}
	if err != nil {
		return sdk.RestoreEvidence{}, fmt.Errorf("восстановить точку %s: %w", point.ID, err)
	}
	return evidence, nil
}

func (r *Restorer) openDocument(ctx context.Context, req RestoreRequest) (string, error) {
	id := req.IdempotencyKey
	coordinate, err := json.Marshal(map[string]string{
		"coordinate": req.TargetCoordinate,
		"database":   req.TargetDatabase,
	})
	if err != nil {
		return "", fmt.Errorf("сериализовать целевую координату: %w", err)
	}

	_, err = r.DB.ExecContext(ctx,
		`INSERT INTO D_Restores
		 (id, point_ref, initiator_user, target_coordinate, replacement_mode, idempotency_key, status)
		 VALUES (?,?,?,?,?,?, 'RUNNING')`,
		id, req.PointID, req.Initiator, string(coordinate), req.ReplacementMode, req.IdempotencyKey)
	if err != nil {
		// Повтор с тем же ключом — не второй restore, а тот же самый:
		// идемпотентность (инв. 29).
		return "", fmt.Errorf("%w: %s", ErrDuplicateRestore, req.IdempotencyKey)
	}
	return id, nil
}

func (r *Restorer) closeDocument(ctx context.Context, restoreID, status, recognized, errText string) error {
	if _, err := r.DB.ExecContext(context.WithoutCancel(ctx),
		`UPDATE D_Restores SET status = ?, recognized_type = ?, error = ?, finished_at = CURRENT_TIMESTAMP
		  WHERE id = ?`,
		status, nullIfEmpty(recognized), nullIfEmpty(errText), restoreID); err != nil {
		return fmt.Errorf("закрыть восстановление %s: %w", restoreID, err)
	}
	return nil
}

// announce поднимает следы события. Governance-алерты здесь не про «сломалось»,
// а про «полная копия оказалась там, где её раньше не было» (§11.2) — их
// адресат ответственный за ПДн, и глушить их нельзя (инв. 26).
func (r *Restorer) announce(
	ctx context.Context, point VerifiablePoint, req RestoreRequest, res RestoreResult,
) error {
	payload := map[string]any{
		"точка":          point.ID,
		"координата":     req.TargetCoordinate,
		"инициатор":      req.Initiator,
		"тип_события":    res.RecognizedType,
		"восстановление": res.RestoreID,
	}

	switch {
	case req.ReplacementMode == sdk.ModeDestructiveOverwrite:
		// Законно, но след обязателен.
		return Raise(ctx, r.DB, Alert{
			Class: sdk.ClassGovernance, Type: AlertDestructiveRestore,
			Severity: sdk.SeverityHigh, SourceID: point.SourceRef, Payload: payload,
		})
	case res.RecognizedType == RestoreFork:
		// Новая поверхность с теми же данными: копия появилась там, где её
		// раньше не было.
		return Raise(ctx, r.DB, Alert{
			Class: sdk.ClassGovernance, Type: AlertForkCreated,
			Severity: sdk.SeverityMedium, SourceID: point.SourceRef, Payload: payload,
		})
	case res.RecognizedType == RestoreRename:
		return Raise(ctx, r.DB, Alert{
			Class: sdk.ClassInfo, Type: "COORDINATE_CHANGED",
			Severity: sdk.SeverityLow, SourceID: point.SourceRef, Payload: payload,
		})
	default:
		// Откат, сделанный самим Архиконом, — штатная операция: распознаём
		// молча, алерта не порождаем (§7).
		return nil
	}
}

func (r *Restorer) coordinateOf(ctx context.Context, sourceRef string) (string, error) {
	var coordinate string
	if err := r.DB.QueryRowContext(ctx,
		`SELECT normalized_coordinate FROM R_Sources WHERE native_id = ?`, sourceRef).Scan(&coordinate); err != nil {
		return "", fmt.Errorf("прочитать координату источника %s: %w", sourceRef, err)
	}
	return coordinate, nil
}
