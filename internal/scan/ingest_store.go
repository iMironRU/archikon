package scan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/archikon/archikon/internal/onec"
)

// lookupBinding — привязана ли координата к источнику (§5.3, память привязок).
func lookupBinding(ctx context.Context, db *sql.DB, coordinate string) (sourceID string, found bool, err error) {
	// Ищем координату и её известные формы: сетевой диск мог быть подключён
	// другой буквой, а база при этом та же (v1.41).
	for _, form := range append([]string{coordinate}, pathAliases(coordinate)...) {
		err := db.QueryRowContext(ctx,
			`SELECT native_id FROM S_CoordinateBindings WHERE normalized_coordinate = ?`,
			form).Scan(&sourceID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", false, fmt.Errorf("прочитать привязку координаты %s: %w", form, err)
		}
		return sourceID, true, nil
	}
	return "", false, nil
}

// fingerprintOf — отпечаток источника (родословная). Пусто, если самореферентна.
func fingerprintOf(ctx context.Context, db *sql.DB, sourceID string) (string, error) {
	var fingerprint sql.NullString
	err := db.QueryRowContext(ctx,
		`SELECT lineage_fingerprint FROM R_Sources WHERE native_id = ?`, sourceID).Scan(&fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("источник %s исчез из-под привязки координаты", sourceID)
	}
	if err != nil {
		return "", fmt.Errorf("прочитать отпечаток источника %s: %w", sourceID, err)
	}
	return fingerprint.String, nil
}

type lineageHolder struct {
	coordinate string
	alive      bool
}

// findByLineage ищет источник с той же родословной.
//
// «Живой» = статус ≠ ABSORBED (§5.3): DEGRADED и LOST тоже живые, иначе
// граница «переезд vs копия» ездила бы вместе с таймингами скана. Если
// носителей несколько, живой важнее — именно его сосуществование делает
// находку копией.
func findByLineage(ctx context.Context, db *sql.DB, lineage string) (sourceID string, holder lineageHolder, found bool, err error) {
	rows, err := db.QueryContext(ctx,
		`SELECT native_id, normalized_coordinate, status FROM R_Sources
		  WHERE lineage_fingerprint = ?
		  ORDER BY CASE status WHEN 'ABSORBED' THEN 1 ELSE 0 END`, lineage)
	if err != nil {
		return "", lineageHolder{}, false, fmt.Errorf("искать источник по родословной: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id, coordinate, status string
		if err := rows.Scan(&id, &coordinate, &status); err != nil {
			return "", lineageHolder{}, false, fmt.Errorf("разобрать источник по родословной: %w", err)
		}
		alive := status != "ABSORBED"
		// Первый живой — то, что нужно: сосуществование именно с ним делает
		// находку копией. ORDER BY уже поднял живых наверх.
		if !found || alive {
			sourceID, holder, found = id, lineageHolder{coordinate: coordinate, alive: alive}, true
		}
		if alive {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return "", lineageHolder{}, false, fmt.Errorf("искать источник по родословной: %w", err)
	}
	return sourceID, holder, found, nil
}

// registerNew заводит новый источник с присвоенной идентичностью (инв. 6) и
// привязывает координату.
func registerNew(ctx context.Context, db *sql.DB, candidate Candidate, lineage, _ string) (IngestResult, error) {
	newID, err := insertSource(ctx, db, candidate, lineage)
	if err != nil {
		return IngestResult{Candidate: candidate}, err
	}
	if err := bindCoordinate(ctx, db, candidate.Coordinate, newID, false); err != nil {
		return IngestResult{Candidate: candidate, SourceID: newID}, err
	}
	return IngestResult{Outcome: OutcomeNew, SourceID: newID, Candidate: candidate}, nil
}

// registerBare заводит источник, но НЕ привязывает координату: для копий и
// спорных случаев привязку ставит решение оператора, а не сам факт находки.
func registerBare(ctx context.Context, db *sql.DB, candidate Candidate) (string, error) {
	return insertSource(ctx, db, candidate, "")
}

func insertSource(ctx context.Context, db *sql.DB, candidate Candidate, lineage string) (string, error) {
	newID := uuid.NewString()

	// Родословная: family_guid для MSSQL, иначе самореферентна = native_id
	// (§6.1). NULL в колонке означает «самореферентна», сравнения это не ломает.
	var fingerprint any
	if lineage != "" {
		fingerprint = lineage
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("начать транзакцию источника: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO R_Sources
		 (native_id, name, source_type, engine, normalized_coordinate, coordinate_form,
		  lineage_fingerprint, connection_1c, connection_db, status,
		  config_name, config_version, config_checked_at, config_format, config_tables, config_incomplete)
		 VALUES (?,?,?,?,?,?,?,?,?, 'DISCOVERED', ?,?,?,?,?,?)`,
		newID, candidate.Name, candidate.Kind, candidate.Engine,
		candidate.Coordinate, candidate.CoordinateForm, fingerprint,
		connection1C(candidate), connectionDB(candidate),
		configName(candidate), configVersion(candidate), configCheckedAt(candidate),
		configFormat(candidate), configTables(candidate), configIncomplete(candidate)); err != nil {
		return "", fmt.Errorf("завести источник %s: %w", candidate.Name, err)
	}
	if err := recordCoordinateTx(ctx, tx, newID, candidate); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("зафиксировать источник %s: %w", candidate.Name, err)
	}
	return newID, nil
}

// configName/configVersion/configCheckedAt — конфигурация файловой базы.
//
// Пусто у клиент-серверных баз и у файловых, которые ещё не читались. Время
// проверки пишем отдельно: пустое имя без времени — «не смотрели», пустое имя
// со временем — «смотрели, в базе этого нет».
func configName(c Candidate) any {
	if c.ConfigName == "" {
		return nil
	}
	return c.ConfigName
}

func configFormat(c Candidate) any {
	if c.ConfigFormat == "" {
		return nil
	}
	return c.ConfigFormat
}

func configTables(c Candidate) any {
	if c.ConfigTables <= 0 {
		return nil
	}
	return c.ConfigTables
}

// configIncomplete — пишем только «да». Признак «обновление не завершено» пока
// не определяется (см. third_party/1cdinfo/oned/reader.go): записывать «0»
// значило бы утверждать «проверили, всё завершено», чего мы не знаем.
func configIncomplete(c Candidate) any {
	if c.ConfigIncomplete {
		return 1
	}
	return nil
}

func configVersion(c Candidate) any {
	if c.ConfigVersion == "" {
		return nil
	}
	return c.ConfigVersion
}

func configCheckedAt(c Candidate) any {
	if c.Kind != KindFile || (c.ConfigName == "" && c.ConfigVersion == "") {
		return nil
	}
	return time.Now().UTC()
}

// connection1C — строка подключения файловой базы, как её пишет платформа:
// `File="D:\bases\buh";` (design-doc §1.2, v1.2). Путь — в исходном регистре:
// координата идентичности нормализована, а стратегии нужен путь, по которому
// базу действительно открыть. Для клиент-серверных пока пусто — подключение к
// СУБД стратегия берёт из connection_db.
func connection1C(candidate Candidate) any {
	if candidate.Kind != KindFile || candidate.Path == "" {
		return nil
	}
	return onec.FileConnect(candidate.Path)
}

// connectionDB собирает observed-адрес СУБД для клиент-серверного источника.
// Секретов тут нет: креды бэкапа отдельно, в S_Secrets.
//
// registry_host — не факт от 1С, а факт наблюдения: с какого хоста прочитан
// реестр кластера. По нему разрешается «локальный» адрес СУБД (v1.31).
func connectionDB(candidate Candidate) any {
	if candidate.Kind != KindClientServer || candidate.DBServer == "" {
		return nil
	}
	if candidate.RegistryHost != "" {
		return fmt.Sprintf(`{"server":%q,"database":%q,"registry_host":%q}`,
			candidate.DBServer, candidate.DBName, candidate.RegistryHost)
	}
	return fmt.Sprintf(`{"server":%q,"database":%q}`, candidate.DBServer, candidate.DBName)
}

func recordCoordinateTx(ctx context.Context, tx *sql.Tx, sourceID string, candidate Candidate) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO S_CoordinateHistory (native_id, normalized_coordinate, coordinate_form)
		 VALUES (?,?,?)`, sourceID, candidate.Coordinate, candidate.CoordinateForm); err != nil {
		return fmt.Errorf("записать координату в историю: %w", err)
	}
	return nil
}

func bindCoordinate(ctx context.Context, db *sql.DB, coordinate, sourceID string, byOperator bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("начать транзакцию привязки: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := bindCoordinateTx(ctx, tx, coordinate, sourceID, byOperator); err != nil {
		return err
	}
	return tx.Commit()
}

func bindCoordinateTx(ctx context.Context, tx *sql.Tx, coordinate, sourceID string, byOperator bool) error {
	confirmed := 0
	if byOperator {
		confirmed = 1
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO S_CoordinateBindings (normalized_coordinate, native_id, confirmed_by_operator)
		 VALUES (?,?,?)
		 ON CONFLICT(normalized_coordinate) DO UPDATE SET native_id = excluded.native_id`,
		coordinate, sourceID, confirmed); err != nil {
		return fmt.Errorf("привязать координату %s: %w", coordinate, err)
	}
	// Ту же базу можно увидеть другой формой (`d:/bases/бп` и
	// `//server/share/bases/бп`) — привязываем и её (v1.41). Координата при
	// этом не меняется: она осталась той, какой её увидели.
	for _, alias := range pathAliases(coordinate) {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO S_CoordinateBindings (normalized_coordinate, native_id, confirmed_by_operator)
			 VALUES (?,?,?)
			 ON CONFLICT(normalized_coordinate) DO NOTHING`,
			alias, sourceID, confirmed); err != nil {
			return fmt.Errorf("привязать вторую форму %s: %w", alias, err)
		}
	}
	return nil
}

// touchSource отмечает, что источник виден, и возвращает его в OK, если он
// числился пропавшим/деградировавшим. Штатную базу в OK трогать не нужно, но
// пересканы дешевле, чем ветвление ради этого.
//
// Строка подключения файловой базы освежается: это observed-факт вне контура
// идентичности (регистр пути мог смениться, источник мог быть заведён до того,
// как сканер начал её писать).
func touchSource(ctx context.Context, db *sql.DB, sourceID string, candidate Candidate) error {
	if _, err := db.ExecContext(ctx,
		`UPDATE R_Sources
		    SET last_scan_at = CURRENT_TIMESTAMP,
		        status = CASE WHEN status IN ('LOST','DEGRADED','DISCOVERED') THEN 'OK' ELSE status END,
		        connection_1c = COALESCE(?, connection_1c),
		        connection_db = COALESCE(?, connection_db),
		        config_name = COALESCE(?, config_name),
		        config_version = COALESCE(?, config_version),
		        config_checked_at = COALESCE(?, config_checked_at),
		        config_format = COALESCE(?, config_format),
		        config_tables = COALESCE(?, config_tables),
		        config_incomplete = COALESCE(?, config_incomplete)
		  WHERE native_id = ?`,
		connection1C(candidate), connectionDB(candidate),
		configName(candidate), configVersion(candidate), configCheckedAt(candidate),
		configFormat(candidate), configTables(candidate), configIncomplete(candidate), sourceID); err != nil {
		return fmt.Errorf("отметить источник %s как видимый: %w", sourceID, err)
	}
	return nil
}

// findByCoordinate — источник, который уже занимает эту координату, независимо
// от привязки. Нужен ровно для одного: не завести второй источник там, где
// запись уже есть, но привязка ещё не поставлена (копия ждёт решения оператора).
func findByCoordinate(ctx context.Context, db *sql.DB, coordinate string) (string, bool, error) {
	if coordinate == "" {
		return "", false, nil
	}
	var id string
	err := db.QueryRowContext(ctx,
		`SELECT native_id FROM R_Sources
		  WHERE normalized_coordinate = ? AND status <> 'ABSORBED'
		  ORDER BY (status = 'PARKED'), native_id
		  LIMIT 1`, coordinate).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("найти источник по координате %s: %w", coordinate, err)
	}
	return id, true, nil
}
