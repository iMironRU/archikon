package core

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// SpaceReport — замер места в хранилище (v1.13).
type SpaceReport struct {
	DestinationID string
	Free, Total   int64
	// Unlimited — квота не задана (S3 без квоты): места для Архикона не меряем.
	Unlimited bool
	// Err — замер не удался: нет доступа, нет бакета, каталог пропал. Замер
	// заодно и проверка доступа.
	Err       string
	CheckedAt time.Time
	// Immutability — что хранилище ответило про Object Lock (nil — не спрашивали:
	// назначение не умеет или заблокирован не будет).
	Immutability *sdk.ImmutabilityProbe
	// ImmutabilityErr — спросить не удалось (сеть, ключи): это не «lock есть».
	ImmutabilityErr string
}

// DefaultLowSpacePct — порог «мало места» по умолчанию: свободно меньше 10 %.
// Общий вопрос порогов (мастер §15) открыт; демон берёт значение из флага.
const DefaultLowSpacePct = 10

// MeasureSpace замеряет одно хранилище и запоминает итог в S_DestinationSpace.
//
// Замер — CheckQuota плагина: у папки это место тома, у S3 — квота минус
// сумма объектов, и заодно проверка ключей и бакета. Поэтому он дорогой и
// делается фоном или по кнопке «проверить доступ», а не на каждый показ списка.
func MeasureSpace(ctx context.Context, db *sql.DB, dests Destinations, destinationID string, now time.Time) SpaceReport {
	rep := SpaceReport{DestinationID: destinationID, CheckedAt: now.UTC()}

	storage, creds, err := dests.For(ctx, destinationID)
	if err == nil {
		rep.Free, rep.Total, err = storage.CheckQuota(ctx, creds)
	}
	switch {
	case err != nil:
		rep.Err = err.Error()
	case rep.Total <= 0:
		// Плагин не знает общего объёма — квота не задана, место не мерим.
		rep.Unlimited, rep.Free, rep.Total = true, 0, 0
	}

	// Тот же проход спрашивает про неизменяемость: оператору нужно знать до
	// первой копии, действительно ли хранилище не даст удалить объект, а не
	// верить галочке в описании назначения.
	if prober, ok := storage.(sdk.ImmutabilityProber); ok && storage != nil {
		probe, perr := prober.ProbeImmutability(ctx, creds)
		if perr != nil {
			rep.ImmutabilityErr = perr.Error()
		} else {
			rep.Immutability = &probe
		}
	}

	var free, total, errText any
	if rep.Err != "" {
		errText = rep.Err
	} else if !rep.Unlimited {
		free, total = rep.Free, rep.Total
	}
	var immutable bool
	var mode, reason any
	var days any
	if rep.Immutability != nil {
		immutable = rep.Immutability.Supported
		if rep.Immutability.Mode != "" {
			mode = rep.Immutability.Mode
		}
		if rep.Immutability.Days > 0 {
			days = rep.Immutability.Days
		}
		if rep.Immutability.Reason != "" {
			reason = rep.Immutability.Reason
		}
	} else if rep.ImmutabilityErr != "" {
		reason = "проверить не удалось: " + rep.ImmutabilityErr
	}
	_, _ = db.ExecContext(context.WithoutCancel(ctx),
		`INSERT INTO S_DestinationSpace (destination_ref, free_bytes, total_bytes, error, checked_at,
		                                 immutable, immutable_mode, immutable_days, immutable_reason)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(destination_ref) DO UPDATE SET
		     free_bytes = excluded.free_bytes, total_bytes = excluded.total_bytes,
		     error = excluded.error, checked_at = excluded.checked_at,
		     immutable = excluded.immutable, immutable_mode = excluded.immutable_mode,
		     immutable_days = excluded.immutable_days, immutable_reason = excluded.immutable_reason`,
		destinationID, free, total, errText, rep.CheckedAt, immutable, mode, days, reason)
	return rep
}

// SpaceMonitor — фоновый замер всех хранилищ с порогом (мастер §10.6): мало
// места — операционный алерт до того, как упрётся.
type SpaceMonitor struct {
	DB           *sql.DB
	Destinations Destinations
	// LowPct — порог «мало места», процент свободного; 0 — DefaultLowSpacePct.
	LowPct int
	Now    func() time.Time
}

// Pass замеряет все хранилища и поднимает LOW_SPACE по тем, где свободного
// меньше порога. Напоминание — раз в сутки на хранилище, не на каждый проход.
func (m *SpaceMonitor) Pass(ctx context.Context) ([]SpaceReport, error) {
	rows, err := m.DB.QueryContext(ctx, `SELECT id, name FROM R_Destinations ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("прочитать хранилища: %w", err)
	}
	type dest struct{ id, name string }
	var dests []dest
	for rows.Next() {
		var d dest
		if err := rows.Scan(&d.id, &d.name); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("разобрать хранилище: %w", err)
		}
		dests = append(dests, d)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("прочитать хранилища: %w", err)
	}

	pct := m.LowPct
	if pct <= 0 {
		pct = DefaultLowSpacePct
	}
	var out []SpaceReport
	for _, d := range dests {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		rep := MeasureSpace(ctx, m.DB, m.Destinations, d.id, m.now())
		out = append(out, rep)
		if rep.Err != "" {
			// Замер — заодно проверка доступа: не удался — копиям некуда
			// ложиться, и это видно до ночи (мастер §11.6, v1.18).
			if err := RaiseDailyBy(ctx, m.DB, Alert{
				Class:    sdk.ClassOperational,
				Type:     AlertStorageUnreachable,
				Severity: sdk.SeverityHigh,
				Payload:  map[string]any{"destination_id": d.id, "хранилище": d.name, "reason": rep.Err},
			}, "destination_id", d.id, m.now()); err != nil {
				return out, err
			}
			continue
		}
		if rep.Unlimited || rep.Free*100 >= rep.Total*int64(pct) {
			continue
		}
		if err := m.raiseLow(ctx, d.id, d.name, rep, pct); err != nil {
			return out, err
		}
	}
	return out, nil
}

// raiseLow — LOW_SPACE раз в сутки на хранилище. RaiseOnce различает алерты
// по источнику, а у хранилища его нет — поэтому своя проверка по полю
// destination_id в данных алерта.
func (m *SpaceMonitor) raiseLow(ctx context.Context, id, name string, rep SpaceReport, pct int) error {
	return RaiseDailyBy(ctx, m.DB, Alert{
		Class:    sdk.ClassOperational,
		Type:     AlertLowSpace,
		Severity: sdk.SeverityMedium,
		Payload: map[string]any{
			"destination_id": id,
			"хранилище":      name,
			"свободно":       rep.Free,
			"всего":          rep.Total,
			"порог_процент":  pct,
		},
	}, "destination_id", id, m.now())
}

func (m *SpaceMonitor) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}
