package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/archikon/archikon/pkg/sdk"
)

// Типы алертов, которые поднимает ядро (мастер §11).
const (
	AlertBackupFailed     = "BACKUP_FAILED"
	AlertNoBackupForDays  = "NO_BACKUP_FOR_DAYS"
	AlertPreflightRefused = "PREFLIGHT_REFUSED"
	AlertVerifyRegression = "VERIFY_REGRESSION"
	AlertRotationDone     = "ROTATION_DONE"
	AlertLowSpace         = "LOW_SPACE"
	AlertIntegrityFailed  = "INTEGRITY_FAILED"
	// AlertSelfBackupFailed — самобэкап не отработал: без него DR невозможен,
	// чинить первым (мастер §11.1, v1.11).
	AlertSelfBackupFailed = "SELFBACKUP_FAILED"
	// Governance: полная копия оказалась там, где её раньше не было, либо
	// законное, но необратимое действие над чужими данными (§11.2).
	AlertDestructiveRestore = "DESTRUCTIVE_RESTORE_DONE"
	AlertOverwriteDetected  = "OVERWRITE_DETECTED"
	AlertForkCreated        = "FORK_CREATED"
)

// Alert — факт для маршрутизации. Связь с каналом не хранится: ядро отдаёт
// алерт всем каналам, подписанным на его класс (§11).
type Alert struct {
	Class    string // OPERATIONAL | GOVERNANCE | INFO
	Type     string
	Severity string
	SourceID string
	Payload  map[string]any
}

// Raise записывает алерт.
func Raise(ctx context.Context, db *sql.DB, a Alert) error {
	payload, err := json.Marshal(a.Payload)
	if err != nil {
		return fmt.Errorf("сериализовать алерт %s: %w", a.Type, err)
	}
	var source any
	if a.SourceID != "" {
		source = a.SourceID
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO D_Alerts (id, alert_class, alert_type, severity, source_ref, payload_json)
		 VALUES (?,?,?,?,?,?)`,
		uuid.NewString(), a.Class, a.Type, a.Severity, source, string(payload)); err != nil {
		return fmt.Errorf("записать алерт %s: %w", a.Type, err)
	}
	return nil
}

// RaiseOnce поднимает алерт, если такой же не поднимался за последнее время.
//
// Нужно там, где алерт вытекает из состояния, а не из события: «не бэкапился
// N дней» истинно на каждом тике планировщика, и без подавления дежурный
// получил бы его сотню раз за ночь.
//
// Governance-алерты через эту дверь не ходят: их глушить нельзя (инв. 26).
//
// Сводка по общей причине — RaiseGrouped (v1.37).
func RaiseOnce(ctx context.Context, db *sql.DB, a Alert, within time.Duration) error {
	if a.Class == sdk.ClassGovernance {
		return Raise(ctx, db, a)
	}

	var recent int
	err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM D_Alerts
		  WHERE alert_type = ?
		    AND COALESCE(source_ref,'') = ?
		    AND created_at > ?`,
		a.Type, a.SourceID, time.Now().Add(-within).UTC().Format("2006-01-02 15:04:05")).Scan(&recent)
	if err != nil {
		return fmt.Errorf("проверить недавние алерты %s: %w", a.Type, err)
	}
	if recent > 0 {
		return nil
	}
	return Raise(ctx, db, a)
}

// GroupWindow — сколько живёт сводный алерт: столько же, сколько окно приёма
// решений по упавшей СУБД (шесть часов). Дольше держать смысла нет: за это
// время дежурный либо починил, либо уже знает.
const GroupWindow = 6 * time.Hour

// RaiseGrouped поднимает ОДИН алерт на общую причину и дописывает в него базы.
//
// Зачем: упала СУБД — не бэкапится тридцать баз, и тридцать отдельных сообщений
// («Копия не снялась: нет соединения с СУБД») дежурный начинает пролистывать.
// Причина у них одна, и лечится она одна.
//
// Причина (group) — это текст отказа: у баз одного сервера он совпадает до
// символа, у разных причин — нет. Поэтому база с собственной ошибкой (нет прав
// именно у неё) остаётся отдельным алертом: её причина ни с чьей не совпала.
//
// Возвращает true, если алерт создан или обновлён, и false, если база уже была
// в сводке (тогда это не новое событие, и канал молчит).
func RaiseGrouped(ctx context.Context, db *sql.DB, a Alert, base string, within time.Duration) (bool, error) {
	group, _ := a.Payload["group"].(string)
	if group == "" {
		return true, Raise(ctx, db, a)
	}
	cutoff := time.Now().Add(-within).UTC().Format("2006-01-02 15:04:05")
	var id, payload string
	err := db.QueryRowContext(ctx,
		`SELECT id, payload_json FROM D_Alerts
		  WHERE alert_type = ? AND json_extract(payload_json, '$.group') = ? AND created_at > ?
		  ORDER BY created_at DESC LIMIT 1`, a.Type, group, cutoff).Scan(&id, &payload)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Первая база с этой причиной — обычная запись, дальше дописываем.
	case err != nil:
		return false, fmt.Errorf("найти сводный алерт %s: %w", a.Type, err)
	default:
		var old map[string]any
		if json.Unmarshal([]byte(payload), &old) != nil {
			old = map[string]any{}
		}
		bases := baseList(old["bases"])
		for _, b := range bases {
			if b == base {
				return false, nil // эта база уже в сводке
			}
		}
		next := append(bases, base)
		sort.Strings(next)
		old["bases"] = toAny(next)
		merged, merr := json.Marshal(old)
		if merr != nil {
			return false, fmt.Errorf("собрать сводный алерт: %w", merr)
		}
		if _, uerr := db.ExecContext(ctx,
			`UPDATE D_Alerts SET payload_json = ? WHERE id = ?`, string(merged), id); uerr != nil {
			return false, fmt.Errorf("дописать базу в сводный алерт: %w", uerr)
		}
		return false, nil
	}

	a.Payload["bases"] = []any{base}
	return true, Raise(ctx, db, a)
}

// baseList вытаскивает имена баз из payload, устойчиво к типу (JSON даёт []any).
func baseList(v any) []string {
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string(nil), t...)
	}
	return nil
}

func toAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}
