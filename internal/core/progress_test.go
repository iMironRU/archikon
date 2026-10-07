package core

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// Процент не доходит до 100, пока задача идёт: объём — оценка (v1.12).
// Остаток — линейный по прошедшему времени фазы.
func TestProgressSnapshotMath(t *testing.T) {
	start := time.Date(2026, 10, 7, 3, 0, 0, 0, time.UTC)
	snap := ProgressSnapshot{Phase: PhaseCopy, Done: 250, Total: 1000, PhaseStartedAt: start}

	if pct, ok := snap.Percent(); !ok || pct != 25 {
		t.Fatalf("процент %d (%v), ожидалось 25", pct, ok)
	}
	if eta, ok := snap.ETA(start.Add(time.Minute)); !ok || eta != 3*time.Minute {
		t.Fatalf("остаток %s (%v), ожидалось 3m", eta, ok)
	}

	over := ProgressSnapshot{Done: 1200, Total: 1000, PhaseStartedAt: start}
	if pct, _ := over.Percent(); pct != 99 {
		t.Fatalf("сверх оценки процент %d, ожидалось 99", pct)
	}
	if _, ok := (ProgressSnapshot{Done: 10}).Percent(); ok {
		t.Fatal("без оценки объёма процента быть не должно")
	}
	if _, ok := (ProgressSnapshot{Total: 1000, PhaseStartedAt: start}).ETA(start); ok {
		t.Fatal("пока ничего не сделано, остаток не оценить")
	}
	// Заголовок шифрования в начале потока — не повод считать недели.
	if _, ok := (ProgressSnapshot{Done: 25, Total: 8 << 20, PhaseStartedAt: start}).ETA(start.Add(10 * time.Second)); ok {
		t.Fatal("меньше процента сделано — остаток показывать рано")
	}

	// Пустой учёт — не повод проверять его в каждой задаче.
	var nilProgress *Progress
	meter := nilProgress.Start("x")
	meter.Phase(PhaseCopy, 10)
	meter.Add(5)
	if w := meter.Writer(&bytes.Buffer{}); w == nil {
		t.Fatal("пустой счётчик сломал поток")
	}
}

// Копия потоком: ход — байты в хранилище к оценке стратегии.
func TestBackupReportsStreamProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("данные"), 1000)
	db, _, _, req := backupEnv(t, payload, true)
	req.Encrypt = false
	meter := NewProgress().Start("task")
	req.Meter = meter

	res, err := RunBackup(context.Background(), db, &memKeyring{}, req)
	if err != nil {
		t.Fatal(err)
	}
	snap := meter.Snapshot()
	if snap.Phase != PhaseCopy || snap.Total != int64(len(payload)) || snap.Done != res.Size {
		t.Fatalf("ход: %+v, размер артефакта %d", snap, res.Size)
	}
}

// Копия через staging: пока СУБД пишет файл, байтов не видно; заливка — к
// размеру снятого файла.
func TestBackupReportsStagingProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("данные"), 1000)
	db, _, _, req := backupEnv(t, payload, false)
	req.Encrypt = false
	meter := NewProgress().Start("task")
	req.Meter = meter

	if _, err := RunBackup(context.Background(), db, &memKeyring{}, req); err != nil {
		t.Fatal(err)
	}
	snap := meter.Snapshot()
	if snap.Phase != PhaseUpload || snap.Total != int64(len(payload)) || snap.Done != snap.Total {
		t.Fatalf("ход заливки: %+v", snap)
	}
}

// Восстановление по частям: проверки и документ — сразу, работа — потом;
// пока стратегия применяет файл, ход виден как фаза «применение» (v1.12).
func TestRestorePrepareThenExecute(t *testing.T) {
	s := newVerifySetup(t, []byte("копия базы"), false, true)
	confirm(t, s)
	restorer, method := newRestorer(t, s)
	restorer.Progress = NewProgress()

	prepared, err := restorer.Prepare(context.Background(), RestoreRequest{
		PointID:         s.pointID,
		Initiator:       "оператор",
		TargetDatabase:  "buh_restored",
		ReplacementMode: sdk.ModeSafeNewInstance,
		IdempotencyKey:  "key-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	var status string
	if err := s.db.QueryRow(`SELECT status FROM D_Restores WHERE id = ?`, prepared.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "RUNNING" {
		t.Fatalf("после подготовки документ %s, ожидался RUNNING", status)
	}

	var seen ProgressSnapshot
	method.onRestore = func() { seen, _ = restorer.Progress.Get(prepared.ID) }
	if _, err := restorer.Execute(context.Background(), prepared); err != nil {
		t.Fatal(err)
	}
	if seen.Phase != PhaseApply {
		t.Fatalf("пока СУБД применяет файл, фаза %q, ожидалась apply", seen.Phase)
	}
	if _, running := restorer.Progress.Get(prepared.ID); running {
		t.Fatal("ход закончившегося восстановления остался в реестре")
	}

	var finished bool
	if err := s.db.QueryRow(`SELECT status, finished_at IS NOT NULL FROM D_Restores WHERE id = ?`, prepared.ID).
		Scan(&status, &finished); err != nil {
		t.Fatal(err)
	}
	if status != "SUCCESS" || !finished {
		t.Fatalf("итог: %s, время окончания записано: %v", status, finished)
	}
}

// В фоне отказ больше некому вернуть — причина остаётся в документе.
func TestRestoreExecuteRecordsReason(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	confirm(t, s)
	restorer, method := newRestorer(t, s)
	method.restoreErr = errors.New("СУБД отказала: нет места")

	prepared, err := restorer.Prepare(context.Background(), RestoreRequest{
		PointID: s.pointID, Initiator: "оператор", TargetDatabase: "buh_test",
		ReplacementMode: sdk.ModeSafeNewInstance, IdempotencyKey: "key-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restorer.Execute(context.Background(), prepared); err == nil {
		t.Fatal("ошибка восстановления проглочена")
	}

	var status, reason string
	if err := s.db.QueryRow(`SELECT status, error FROM D_Restores WHERE id = ?`, prepared.ID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" || !bytes.Contains([]byte(reason), []byte("нет места")) {
		t.Fatalf("документ: %s, причина %q", status, reason)
	}
}
