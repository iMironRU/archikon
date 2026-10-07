package core

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/archikon/archikon/pkg/sdk"
)

// interruptedReason — что записать в задачу, которую оборвала остановка демона.
const interruptedReason = "задача прервана: демон остановился посреди неё"

// InterruptedReport — что закрыла уборка на старте.
type InterruptedReport struct {
	Backups  []string // источники, чья задача копии оборвалась
	Restores int
}

// SweepInterrupted закрывает задачи, оставшиеся RUNNING после падения или
// жёсткой остановки демона (design-doc §0.1, v1.9).
//
// Зовётся на старте, до первого тика: в этот момент ни одна задача идти не
// может — их исполняет только этот процесс. Без уборки строка RUNNING навсегда
// заняла бы семафор источника (инв. 22), а планировщик молча пропускал бы
// базу как «задача ещё идёт».
//
// Оборванная копия — сбой, о нём операционный алерт. Отсчёт расписания идёт
// от последней удачной копии, поэтому слот, в который упала задача, остался
// неотработанным — планировщик снимет копию на ближайшем тике. Недописанный
// артефакт без meta.yml в каталог не попадёт (инв. 4).
func SweepInterrupted(ctx context.Context, db *sql.DB) (InterruptedReport, error) {
	var report InterruptedReport

	rows, err := db.QueryContext(ctx,
		`SELECT id, source_ref FROM D_BackupTasks WHERE status = 'RUNNING'`)
	if err != nil {
		return report, fmt.Errorf("найти прерванные задачи: %w", err)
	}
	type task struct{ id, source string }
	var tasks []task
	for rows.Next() {
		var t task
		if err := rows.Scan(&t.id, &t.source); err != nil {
			_ = rows.Close()
			return report, fmt.Errorf("разобрать прерванную задачу: %w", err)
		}
		tasks = append(tasks, t)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return report, fmt.Errorf("найти прерванные задачи: %w", err)
	}

	for _, t := range tasks {
		if err := closeTask(ctx, db, t.id, "FAILED", "", interruptedReason); err != nil {
			return report, err
		}
		if err := Raise(ctx, db, Alert{
			Class:    sdk.ClassOperational,
			Type:     AlertBackupFailed,
			Severity: sdk.SeverityHigh,
			SourceID: t.source,
			Payload:  map[string]any{"reason": interruptedReason, "задача": t.id},
		}); err != nil {
			return report, err
		}
		report.Backups = append(report.Backups, t.source)
	}

	// Оборванное восстановление: цель могла остаться недовосстановленной —
	// безопасный режим держит её во временной базе, но документ должен
	// говорить правду, а не «идёт» вечно.
	res, err := db.ExecContext(ctx,
		`UPDATE D_Restores SET status = 'FAILED', error = ?, finished_at = CURRENT_TIMESTAMP
		  WHERE status = 'RUNNING'`, "восстановление прервано: демон остановился посреди него")
	if err != nil {
		return report, fmt.Errorf("закрыть прерванные восстановления: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return report, fmt.Errorf("закрыть прерванные восстановления: %w", err)
	}
	report.Restores = int(n)
	return report, nil
}
