// Package intent — журнал намерений и его проекция в read-model.
//
// Основание: archikon.md §5.3 (СобытиеНамерения), design-doc §1.1, §6.2.
//
// Намерение — версионируемый факт, forward-only (инв. 13): правда живёт в
// append-only журнале, а таблицы справочников — его проекция. Отсюда два
// следствия, ради которых всё и затевалось: намерение целиком переносится в
// самобэкап и разворачивается на чистом инстансе при DR (§6.2), а история
// «кто что настроил» не теряется при правках.
package intent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Типы сущностей намерения. Observed-состояние (статусы, координаты, отпечатки)
// в журнал НЕ попадает: его приносит сканер, оно восстанавливается пересканом.
const (
	EntityPolicy        = "Policy"
	EntityDestination   = "Destination"
	EntityChannel       = "Channel"
	EntitySourceDesired = "SourceDesired"
	EntityMask          = "Mask"
	// EntityInstanceSetting — настройка инстанса (самобэкап), v1.11.
	EntityInstanceSetting = "InstanceSetting"
	// EntityPointPin — закрепление точки (v1.25): ручной pin — audit-факт.
	EntityPointPin = "PointPin"
)

const (
	ActionCreate = "CREATE"
	ActionUpdate = "UPDATE"
	ActionDelete = "DELETE"
)

// Event — запись журнала.
type Event struct {
	ID         int64
	EventTime  time.Time
	EntityType string
	EntityID   string
	Action     string
	Payload    json.RawMessage // desired-state, БЕЗ секретов
}

var (
	ErrUnknownEntity = errors.New("неизвестный тип сущности намерения")
	ErrUnknownAction = errors.New("неизвестное действие")
	ErrEmptyEntityID = errors.New("не указан идентификатор сущности")
)

// SecretInPayloadError — в payload попало похожее на секрет поле.
// Журнал уходит в git-экспорт и в самобэкап, поэтому проверка жёсткая:
// креды живут в S_Secrets под envelope и вводятся вручную при DR (§6.2).
type SecretInPayloadError struct{ Field string }

func (e *SecretInPayloadError) Error() string {
	return fmt.Sprintf("поле %q похоже на секрет: креды хранятся в S_Secrets, в журнал намерений не пишутся", e.Field)
}

// Store — журнал вместе с проекцией. Запись намерения и материализация
// read-model происходят в одной транзакции: разъехаться они не могут.
type Store struct{ db *sql.DB }

func New(db *sql.DB) *Store { return &Store{db: db} }

// Record записывает намерение и сразу проецирует его в справочники.
func (s *Store) Record(ctx context.Context, e Event) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("начать транзакцию намерения: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	id, err := RecordTx(ctx, tx, e)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("зафиксировать намерение: %w", err)
	}
	return id, nil
}

// RecordTx — то же внутри чужой транзакции: когда намерение неотделимо от
// другой записи (решение оператора о природе источника и назначенная при этом
// политика) и разъехаться они не должны.
func RecordTx(ctx context.Context, tx *sql.Tx, e Event) (int64, error) {
	if len(e.Payload) == 0 {
		e.Payload = json.RawMessage("{}")
	}
	if err := validate(e); err != nil {
		return 0, err
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO S_IntentJournal(entity_type, entity_id, action, payload) VALUES (?,?,?,?)`,
		e.EntityType, e.EntityID, e.Action, string(e.Payload))
	if err != nil {
		return 0, fmt.Errorf("записать намерение: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("получить номер события: %w", err)
	}
	e.ID = id

	if err := project(ctx, tx, e); err != nil {
		return 0, err
	}
	return id, nil
}

// Events возвращает журнал начиная со следующего за afterID события.
// Хронология сквозная — на ней держится и replay, и git-экспорт.
func (s *Store) Events(ctx context.Context, afterID int64) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, event_time, entity_type, entity_id, action, payload
		   FROM S_IntentJournal WHERE id > ? ORDER BY id`, afterID)
	if err != nil {
		return nil, fmt.Errorf("прочитать журнал: %w", err)
	}
	defer rows.Close()

	var out []Event
	for rows.Next() {
		var (
			e       Event
			payload string
		)
		if err := rows.Scan(&e.ID, &e.EventTime, &e.EntityType, &e.EntityID, &e.Action, &payload); err != nil {
			return nil, fmt.Errorf("разобрать событие: %w", err)
		}
		e.Payload = json.RawMessage(payload)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("прочитать журнал: %w", err)
	}
	return out, nil
}

// Replay пересобирает read-model с нуля по журналу — шаг 4 DR-мастера (§6.2).
// Проекция сносится и строится заново; журнал не трогается.
func (s *Store) Replay(ctx context.Context) error {
	events, err := s.Events(ctx, 0)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("начать транзакцию replay: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Порядок обратный зависимостям: политики держат источники, назначения —
	// точки. Точки и источники не сносим: это не намерение, а факты и observed.
	for _, table := range []string{"R_InstanceSettings", "R_ExclusionMasks", "R_NotificationChannels", "R_Policies"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return fmt.Errorf("очистить %s: %w", table, err)
		}
	}

	for _, e := range events {
		if err := project(ctx, tx, e); err != nil {
			return fmt.Errorf("событие %d: %w", e.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("зафиксировать replay: %w", err)
	}
	return nil
}

func validate(e Event) error {
	switch e.EntityType {
	case EntityPolicy, EntityDestination, EntityChannel, EntitySourceDesired, EntityMask,
		EntityInstanceSetting, EntityPointPin:
	default:
		return fmt.Errorf("%w: %q", ErrUnknownEntity, e.EntityType)
	}
	switch e.Action {
	case ActionCreate, ActionUpdate, ActionDelete:
	default:
		return fmt.Errorf("%w: %q", ErrUnknownAction, e.Action)
	}
	if strings.TrimSpace(e.EntityID) == "" {
		return ErrEmptyEntityID
	}
	var decoded any
	if err := json.Unmarshal(e.Payload, &decoded); err != nil {
		return fmt.Errorf("payload не JSON: %w", err)
	}
	return assertNoSecrets(decoded)
}

// secretish — фрагменты имён полей, за которыми обычно стоят креды.
var secretish = []string{
	"password", "passwd", "passphrase", "secret", "token", "credential",
	"creds", "private_key", "privatekey", "api_key", "apikey",
	"access_key", "accesskey", "secret_key", "secretkey", "dek", "kek",
}

func assertNoSecrets(v any) error {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			lower := strings.ToLower(k)
			for _, bad := range secretish {
				if strings.Contains(lower, bad) {
					return &SecretInPayloadError{Field: k}
				}
			}
			if err := assertNoSecrets(val); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range t {
			if err := assertNoSecrets(item); err != nil {
				return err
			}
		}
	}
	return nil
}
