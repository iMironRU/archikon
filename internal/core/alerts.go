package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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
// TODO(открытый вопрос, мастер §15): полноценная дедупликация — упала одна СУБД,
// не бэкапится 50 баз: один сводный алерт или пятьдесят.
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
