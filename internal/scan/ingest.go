package scan

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/archikon/archikon/internal/core"
)

// Дерево распознавания (design-doc §5.3) — приём кандидатов в R_Sources.
//
// Сканер нашёл базу; ядро решает, что это: знакомая, новая, переехавшая,
// копия или затёртая координата. Само дерево решений НЕ совершает переходов
// природы — они за оператором (инв. 12). Оно либо действует штатно (новая
// база, переезд), либо заводит вопрос.

// Outcome — что дерево распознало.
type Outcome string

const (
	OutcomeKnown       Outcome = "KNOWN"        // знакомая координата, отпечаток совпал
	OutcomeNew         Outcome = "NEW"          // новая база, присвоен native_id
	OutcomeMoved       Outcome = "MOVED"        // та же линия, координата сменилась
	OutcomeCopy        Outcome = "COPY"         // та же родословная на другой живой координате
	OutcomeOverwrite   Outcome = "OVERWRITE"    // чужая линия затёрла знакомую координату
	OutcomeNeedsAnswer Outcome = "NEEDS_ANSWER" // метка помнит другое место — вопрос оператору
	OutcomeRestoreSeen Outcome = "RESTORE_SEEN" // сторонний restore — вопрос оператору
)

// IngestResult — итог приёма одного кандидата.
type IngestResult struct {
	Outcome   Outcome
	SourceID  string
	Candidate Candidate
}

// Ingest проводит одного кандидата через дерево.
//
// lineage — родословная от СУБД (family_guid для MSSQL), пустая для 1С/PG и
// файловых: там родословной нет, она самореферентна (§6.1). Читает её
// вызывающий через стратегию — сюда она приходит уже готовой, чтобы дерево
// оставалось расчётным и проверялось без СУБД.
//
// markerDir — каталог файловой базы для метки (пусто для клиент-серверных).
func Ingest(
	ctx context.Context, db *sql.DB, candidate Candidate, lineage, markerDir string,
) (IngestResult, error) {
	result := IngestResult{Candidate: candidate}

	binding, known, err := lookupBinding(ctx, db, candidate.Coordinate)
	if err != nil {
		return result, err
	}

	if known {
		return ingestKnownCoordinate(ctx, db, candidate, binding, lineage)
	}
	return ingestNewCoordinate(ctx, db, candidate, lineage, markerDir)
}

// ingestKnownCoordinate — координата уже привязана к источнику.
// Сверяем отпечаток: та же линия продолжается или чужая затёрла место.
func ingestKnownCoordinate(
	ctx context.Context, db *sql.DB, candidate Candidate, boundSourceID, lineage string,
) (IngestResult, error) {
	result := IngestResult{Candidate: candidate, SourceID: boundSourceID}

	fingerprint, err := fingerprintOf(ctx, db, boundSourceID)
	if err != nil {
		return result, err
	}

	// Отпечаток клиент-серверной базы — родословная. Совпал → та же линия.
	// Не совпал → на координате оказалась ЧУЖАЯ родословная: линия рвётся.
	if lineage != "" && fingerprint != "" && lineage != fingerprint {
		return ingestOverwrite(ctx, db, candidate, boundSourceID)
	}

	// Штатно: та же база на своём месте. Возвращаем её в OK, если она числилась
	// пропавшей или деградировавшей, — координата снова видна.
	if err := touchSource(ctx, db, boundSourceID, candidate); err != nil {
		return result, err
	}
	result.Outcome = OutcomeKnown
	return result, nil
}

// ingestOverwrite — знакомую координату заняла чужая линия (§5.3).
//
// Вытеснен ПРЕЖНИЙ источник, а не новая база: его точки живы и restorable
// (точка ≠ координата, инв. 2). Громкий governance-алерт — возможно, уничтожена
// боевая. Авто-действий нет: форс-бэкап или откат предлагаем, кнопку жмёт
// человек.
func ingestOverwrite(
	ctx context.Context, db *sql.DB, candidate Candidate, displacedSourceID string,
) (IngestResult, error) {
	result := IngestResult{Candidate: candidate, SourceID: displacedSourceID, Outcome: OutcomeOverwrite}

	if _, err := db.ExecContext(ctx,
		`UPDATE R_Sources SET status = 'DISPLACED' WHERE native_id = ?`, displacedSourceID); err != nil {
		return result, fmt.Errorf("отметить вытеснение источника %s: %w", displacedSourceID, err)
	}

	if err := core.Raise(ctx, db, core.Alert{
		Class:    "GOVERNANCE",
		Type:     core.AlertOverwriteDetected,
		Severity: "HIGH",
		SourceID: displacedSourceID,
		Payload: map[string]any{
			"координата":    candidate.Coordinate,
			"вытесненный":   displacedSourceID,
			"новая_база":    candidate.Name,
			"что_проверить": "возможно, боевая база затёрта чужим восстановлением",
		},
	}); err != nil {
		return result, err
	}
	return result, nil
}

// ingestNewCoordinate — координаты в памяти привязок нет.
// Развилка: клиент-серверная идёт по родословной, файловая — по метке.
func ingestNewCoordinate(
	ctx context.Context, db *sql.DB, candidate Candidate, lineage, markerDir string,
) (IngestResult, error) {
	// Координата без привязки, но уже занятая источником — так бывает у копии,
	// которая ждёт решения оператора: привязку копии ставит именно решение, и до
	// него следующий проход скана заводил ещё одну такую же запись. Каждый скан
	// плодил дубль, и список копий превращался в мусор (v1.42).
	if knownID, ok, err := findByCoordinate(ctx, db, candidate.Coordinate); err != nil {
		return IngestResult{Candidate: candidate}, err
	} else if ok {
		if err := touchSource(ctx, db, knownID, candidate); err != nil {
			return IngestResult{Candidate: candidate, SourceID: knownID}, err
		}
		return IngestResult{Outcome: OutcomeNeedsAnswer, SourceID: knownID, Candidate: candidate}, nil
	}

	if lineage != "" {
		return ingestByLineage(ctx, db, candidate, lineage)
	}
	if markerDir != "" {
		return ingestByMarker(ctx, db, candidate, markerDir)
	}
	// Ни родословной, ни каталога для метки — принять как новую можно, но
	// отпечатка у неё не будет. Для клиент-серверной без family_guid (1С/PG)
	// это норма: родословная самореферентна.
	return registerNew(ctx, db, candidate, "", "")
}

// ingestByLineage — есть family_guid. Ищем источник с той же родословной.
func ingestByLineage(ctx context.Context, db *sql.DB, candidate Candidate, lineage string) (IngestResult, error) {
	sibling, form, found, err := findByLineage(ctx, db, lineage)
	if err != nil {
		return IngestResult{Candidate: candidate}, err
	}
	if !found {
		// Родословной такой не знаем — новая база с этой родословной.
		return registerNew(ctx, db, candidate, lineage, "")
	}

	// Родословная известна. Живёт ли её носитель на СВОЕЙ координате сейчас?
	// «Живой» = статус ≠ ABSORBED (DEGRADED/LOST тоже живые, §5.3): иначе
	// граница «переезд vs копия» зависела бы от таймингов скана.
	if form.alive {
		// Оригинал жив на другой координате, а тут — та же родословная:
		// сосуществуют → КОПИЯ (инв. 9). Паркуем и спрашиваем оператора.
		return ingestCopy(ctx, db, candidate, sibling)
	}

	// Носитель родословной больше не виден на прежнем месте → база переехала
	// (переезд/переименование). Обновляем координату той же линии.
	return ingestMoved(ctx, db, candidate, sibling, form.coordinate)
}

// ingestCopy — обнаружена копия. Заводим кандидата, паркуем, вопрос оператору.
func ingestCopy(ctx context.Context, db *sql.DB, candidate Candidate, originalID string) (IngestResult, error) {
	// Копия — это новый источник с ролью COPY: у неё своя координата и своя
	// идентичность, роднит их только родословная.
	newID, err := registerBare(ctx, db, candidate)
	if err != nil {
		return IngestResult{Candidate: candidate}, err
	}
	if _, err := core.RegisterCopyCandidate(ctx, db, newID, originalID, "DETECTED_BY_SCANNER"); err != nil {
		return IngestResult{Candidate: candidate, SourceID: newID}, err
	}
	return IngestResult{Outcome: OutcomeCopy, SourceID: newID, Candidate: candidate}, nil
}

// ingestMoved — та же линия на новой координате: переезд, не копия.
func ingestMoved(
	ctx context.Context, db *sql.DB, candidate Candidate, sourceID, oldCoordinate string,
) (IngestResult, error) {
	result := IngestResult{Outcome: OutcomeMoved, SourceID: sourceID, Candidate: candidate}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("начать транзакцию переезда: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Закрываем прежнюю координату в истории и открываем новую.
	if _, err := tx.ExecContext(ctx,
		`UPDATE S_CoordinateHistory SET observed_to = CURRENT_TIMESTAMP
		  WHERE native_id = ? AND observed_to IS NULL`, sourceID); err != nil {
		return result, fmt.Errorf("закрыть прежнюю координату источника %s: %w", sourceID, err)
	}
	if err := recordCoordinateTx(ctx, tx, sourceID, candidate); err != nil {
		return result, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE R_Sources SET normalized_coordinate = ?, coordinate_form = ?, status = 'OK'
		  WHERE native_id = ?`, candidate.Coordinate, candidate.CoordinateForm, sourceID); err != nil {
		return result, fmt.Errorf("обновить координату источника %s: %w", sourceID, err)
	}
	// Прежняя координата больше не привязана к источнику: она освободилась.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM S_CoordinateBindings WHERE normalized_coordinate = ?`, oldCoordinate); err != nil {
		return result, fmt.Errorf("снять прежнюю привязку координаты: %w", err)
	}
	if err := bindCoordinateTx(ctx, tx, candidate.Coordinate, sourceID, false); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("зафиксировать переезд: %w", err)
	}

	// Переезд координаты — инфо-факт (§11.3), не операционный: чинить нечего.
	if err := core.Raise(ctx, db, core.Alert{
		Class: "INFO", Type: "COORDINATE_DRIFT", Severity: "LOW", SourceID: sourceID,
		Payload: map[string]any{"старая": oldCoordinate, "новая": candidate.Coordinate},
	}); err != nil {
		return result, err
	}
	return result, nil
}

// ingestByMarker — файловая база, родословной нет. Правду ищем в метке рядом.
func ingestByMarker(ctx context.Context, db *sql.DB, candidate Candidate, markerDir string) (IngestResult, error) {
	marker, hasMarker, err := ReadMarker(markerDir)
	if err != nil {
		return IngestResult{Candidate: candidate}, err
	}

	if !hasMarker {
		// Метки нет → новая база. Присваиваем native_id и помечаем.
		return registerNewFile(ctx, db, candidate, markerDir)
	}

	// Метка есть. Путь в ней ≠ фактический → «метка помнит другое место»:
	// копия или переезд? Молча не решаем — вопрос оператору, ответ запомним.
	markerCoordinate, _ := NormalizePath(marker.Path)
	if markerCoordinate != candidate.Coordinate {
		return ingestMarkerMismatch(ctx, db, candidate, marker)
	}

	// Путь совпал → штатно. Привязку координаты подтверждаем.
	if err := bindCoordinate(ctx, db, candidate.Coordinate, marker.NativeID, false); err != nil {
		return IngestResult{Candidate: candidate}, err
	}
	if err := touchSource(ctx, db, marker.NativeID, candidate); err != nil {
		return IngestResult{Candidate: candidate, SourceID: marker.NativeID}, err
	}
	return IngestResult{Outcome: OutcomeKnown, SourceID: marker.NativeID, Candidate: candidate}, nil
}

// ingestMarkerMismatch — метка помнит другое место. Заводим вопрос оператору.
//
// Это ветвь «копия или переезд» для файловых: система не знает, скопировали
// базу или перенесли, и решает оператор. До ответа считаем кандидата отдельным
// источником, привязанным к тому же native_id из метки, но с новой координатой,
// и оставляем ожидающее решение.
func ingestMarkerMismatch(ctx context.Context, db *sql.DB, candidate Candidate, marker Marker) (IngestResult, error) {
	// Источник из метки существует? Если да — это либо его переезд, либо копия
	// рядом; в обоих случаях спрашиваем. Создаём отдельного кандидата-источника
	// под новой координатой и заводим распознавание против исходного.
	newID, err := registerBare(ctx, db, candidate)
	if err != nil {
		return IngestResult{Candidate: candidate}, err
	}
	if _, err := core.RegisterCopyCandidate(ctx, db, newID, marker.NativeID, "MARKER_PATH_MISMATCH"); err != nil {
		return IngestResult{Candidate: candidate, SourceID: newID}, err
	}
	return IngestResult{Outcome: OutcomeNeedsAnswer, SourceID: newID, Candidate: candidate}, nil
}

// registerNewFile заводит новую файловую базу и пишет метку рядом.
func registerNewFile(ctx context.Context, db *sql.DB, candidate Candidate, markerDir string) (IngestResult, error) {
	result, err := registerNew(ctx, db, candidate, "", "")
	if err != nil {
		return result, err
	}
	// Метка последней: источник в БД уже есть, и даже если запись метки
	// сорвётся, повторный скан просто снова заведёт вопрос, а не потеряет базу.
	if err := WriteMarker(markerDir, Marker{NativeID: result.SourceID, Path: candidate.Path}); err != nil {
		return result, err
	}
	return result, nil
}
