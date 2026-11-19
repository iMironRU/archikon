package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// Типы алертов самопроверки (мастер §11.6, v1.18): «не сможет», а не «не смог».
const (
	// AlertSourceNotReady — probe стратегии отказал: ночная копия упадёт.
	AlertSourceNotReady = "SOURCE_NOT_READY"
	// AlertStorageUnreachable — замер места не удался: копиям некуда ложиться.
	AlertStorageUnreachable = "STORAGE_UNREACHABLE"
	// AlertSelfBackupNotConfigured — после потери сервера восстанавливать не из чего.
	AlertSelfBackupNotConfigured = "SELFBACKUP_NOT_CONFIGURED"
	// AlertScanSourceFailed — источник обнаружения не читается: слепое пятно.
	AlertScanSourceFailed = "SCAN_SOURCE_FAILED"
	// AlertScanNewBase — сканер нашёл новую базу, ещё не под защитой (не пропустить).
	AlertScanNewBase = "SCAN_NEW_BASE"
)

// ReadinessDaily — напоминание о невозможности — раз в сутки на объект.
const ReadinessDaily = 24 * time.Hour

// Readiness — итог проверки базы: сможет ли Архикон снять копию.
type Readiness struct {
	SourceID  string
	Method    string
	Status    string // sdk.ProbeOK | sdk.ProbeDegraded | "ERROR"
	Reasons   []string
	CheckedAt time.Time
}

// OK — копию снять можно.
func (r Readiness) OK() bool { return r.Status == sdk.ProbeOK }

// ErrUnknownSource — такой базы нет.
var ErrUnknownSource = errors.New("источник не найден")

// FittingClass — класс метода, которым базу этого движка вообще можно снять.
func FittingClass(engine string) string {
	switch engine {
	case "NONE":
		return sdk.ClassSnapshot
	case "MSSQL":
		return sdk.ClassPhysical
	case "POSTGRESQL":
		return sdk.ClassLogical
	}
	return ""
}

// ProbeSource проверяет базу так же, как начинается задача копии, но без
// копии: метод её политики (без защиты — подходящий движку), учётка из
// секретов, probe стратегии. Итог запоминается в S_SourceReadiness.
//
// Ошибка — только своя (база, неизвестный источник); отказ стратегии — это
// результат с причинами, а не ошибка.
func ProbeSource(ctx context.Context, db *sql.DB, methods MethodResolver, conns ConnectionResolver,
	sourceID string, now time.Time) (Readiness, error) {
	var engine, class string
	err := db.QueryRowContext(ctx,
		`SELECT s.engine, COALESCE(p.method_class, '')
		   FROM R_Sources s
		   LEFT JOIN R_Policies p ON p.id = s.active_policy_id AND p.version = s.active_policy_version
		  WHERE s.native_id = ?`, sourceID).Scan(&engine, &class)
	if errors.Is(err, sql.ErrNoRows) {
		return Readiness{}, ErrUnknownSource
	}
	if err != nil {
		return Readiness{}, fmt.Errorf("прочитать источник %s: %w", sourceID, err)
	}
	if class == "" {
		class = FittingClass(engine)
	}

	rep := Readiness{SourceID: sourceID, CheckedAt: now.UTC()}
	var (
		conn   sdk.ConnectionInfo
		method sdk.MethodStrategy
	)
	method, name, err := methods(engine, class)
	if err != nil {
		rep.Status, rep.Reasons = "ERROR", []string{err.Error()}
	} else {
		rep.Method = name
		var cerr error
		conn, cerr = conns(ctx, ProtectedSource{NativeID: sourceID, Engine: engine})
		var probe sdk.ProbeResult
		if cerr == nil {
			probe, cerr = method.Probe(ctx, conn)
		}
		switch {
		case cerr != nil:
			rep.Status, rep.Reasons = "ERROR", []string{cerr.Error()}
		default:
			rep.Status, rep.Reasons = probe.Status, probe.Reasons
		}
	}
	if rep.Reasons == nil {
		rep.Reasons = []string{}
	}

	// Успешная проверка — единственный момент до первой копии, когда Архикон
	// уже держит в руках креды и живое соединение. Значит именно здесь можно
	// дочитать родословную, не дожидаясь ночной задачи: иначе окно, в котором
	// базу нельзя опознать (переименовали сервер, переставили экземпляр),
	// растягивается до первого бэкапа (v1.44).
	if rep.Status == "READY" {
		confirmLineageOnProbe(ctx, db, method, conn, sourceID)
	}

	reasons, _ := json.Marshal(rep.Reasons)
	if _, err := db.ExecContext(context.WithoutCancel(ctx),
		`INSERT INTO S_SourceReadiness (source_ref, status, method, reasons_json, checked_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(source_ref) DO UPDATE SET
		     status = excluded.status, method = excluded.method,
		     reasons_json = excluded.reasons_json, checked_at = excluded.checked_at`,
		sourceID, rep.Status, rep.Method, string(reasons), rep.CheckedAt); err != nil {
		return rep, fmt.Errorf("запомнить проверку источника %s: %w", sourceID, err)
	}
	return rep, nil
}

// ReadinessMonitor — фоновая самопроверка защищаемых баз (мастер §11.6).
type ReadinessMonitor struct {
	DB          *sql.DB
	Methods     MethodResolver
	Connections ConnectionResolver
	Now         func() time.Time
}

// Pass проверяет каждую защищаемую базу, которую сканер видит (OK или
// DEGRADED). Пропавшие и подменённые не проверяем: про них свои алерты, и
// probe по ним заведомо откажет. Не готова — SOURCE_NOT_READY раз в сутки.
func (m *ReadinessMonitor) Pass(ctx context.Context) ([]Readiness, error) {
	rows, err := m.DB.QueryContext(ctx,
		`SELECT native_id, name FROM R_Sources
		  WHERE active_policy_id IS NOT NULL AND status IN ('OK', 'DEGRADED')
		  ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("прочитать защищаемые источники: %w", err)
	}
	type src struct{ id, name string }
	var sources []src
	for rows.Next() {
		var s src
		if err := rows.Scan(&s.id, &s.name); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("разобрать источник: %w", err)
		}
		sources = append(sources, s)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("прочитать защищаемые источники: %w", err)
	}

	var out []Readiness
	for _, s := range sources {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		rep, err := ProbeSource(ctx, m.DB, m.Methods, m.Connections, s.id, m.now())
		if err != nil {
			return out, err
		}
		out = append(out, rep)
		if rep.OK() {
			continue
		}
		if err := RaiseOnce(ctx, m.DB, Alert{
			Class:    sdk.ClassOperational,
			Type:     AlertSourceNotReady,
			Severity: sdk.SeverityHigh,
			SourceID: s.id,
			Payload: map[string]any{
				"reasons": rep.Reasons,
				"method":  rep.Method,
				"status":  rep.Status,
			},
		}, ReadinessDaily); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (m *ReadinessMonitor) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// RaiseDailyBy — алерт раз в сутки на объект без источника (хранилище,
// поставщик сканера): RaiseOnce различает только source_ref, поэтому объект
// узнаём по полю данных алерта.
func RaiseDailyBy(ctx context.Context, db *sql.DB, a Alert, key, value string, now time.Time) error {
	var recent int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM D_Alerts
		  WHERE alert_type = ? AND json_extract(payload_json, '$.' || ?) = ? AND created_at > ?`,
		a.Type, key, value, now.Add(-ReadinessDaily).UTC().Format("2006-01-02 15:04:05")).Scan(&recent); err != nil {
		return fmt.Errorf("проверить недавние алерты %s: %w", a.Type, err)
	}
	if recent > 0 {
		return nil
	}
	return Raise(ctx, db, a)
}

// confirmLineageOnProbe дочитывает родословную сразу после удачной проверки.
//
// Ошибку не возвращаем и в статус не пишем: родословная — уточнение
// идентичности, а не условие копирования. Не прочиталась — прочитается на
// первой задаче, как раньше.
func confirmLineageOnProbe(ctx context.Context, db *sql.DB, method sdk.MethodStrategy,
	conn sdk.ConnectionInfo, sourceID string) {
	if method == nil || !method.Manifest().ProvidesLineage {
		return
	}
	var stored sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT lineage_fingerprint FROM R_Sources WHERE native_id = ?`, sourceID).Scan(&stored); err != nil {
		return
	}
	if stored.Valid && stored.String != "" {
		return
	}
	// Короткий таймаут: проверка источника не должна висеть из-за лишнего
	// запроса к СУБД, если та отвечает медленно.
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lineage, err := method.ReadLineage(cctx, conn)
	if err != nil || lineage == "" {
		return
	}
	if _, err := db.ExecContext(context.WithoutCancel(ctx),
		`UPDATE R_Sources SET lineage_fingerprint = ?
		  WHERE native_id = ? AND (lineage_fingerprint IS NULL OR lineage_fingerprint = '')`,
		lineage, sourceID); err != nil {
		return
	}
	// Строка в журнале нужна поддержке: по ней видно, что идентичность базы
	// закреплена проверкой, а не ночной задачей.
	log.Printf("источник %s: родословная прочитана проверкой (%s)", sourceID, lineage)
}
