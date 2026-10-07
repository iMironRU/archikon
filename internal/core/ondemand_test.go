package core

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func onDemandEnv(t *testing.T) (*OnDemand, *sync.Mutex) {
	t.Helper()
	db := openDB(t)
	now := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	addPolicy(t, db, "pol-1", 1, "0 3 * * *", now.Add(-48*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)

	lane := &sync.Mutex{}
	sched, _ := newScheduler(t, db, streamingMethod([]byte("данные базы")), now)
	sched.Lane = lane
	jobs := NewOnDemand(context.Background(), sched, &Verifier{DB: db, Lane: lane})
	return jobs, lane
}

func taskStatus(t *testing.T, jobs *OnDemand, taskID string) string {
	t.Helper()
	var status string
	if err := jobs.Scheduler.DB.QueryRow(
		`SELECT status FROM D_BackupTasks WHERE id = ?`, taskID).Scan(&status); err != nil {
		t.Fatalf("задача %s: %v", taskID, err)
	}
	return status
}

// «Снять сейчас» не ждёт расписания: слот 03:00 ещё не наступил, а копия есть.
// Номер задачи известен сразу — по нему оператор найдёт её в истории.
func TestBackupNowIgnoresSchedule(t *testing.T) {
	jobs, _ := onDemandEnv(t)

	taskID, err := jobs.StartBackup(context.Background(), "src-1")
	if err != nil {
		t.Fatal(err)
	}
	jobs.Wait()

	var startedBy string
	if err := jobs.Scheduler.DB.QueryRow(`SELECT started_by FROM D_BackupTasks WHERE id = ?`, taskID).Scan(&startedBy); err != nil {
		t.Fatal(err)
	}
	if startedBy != StartedByOperator {
		t.Fatalf("задача по требованию записана как %q", startedBy)
	}
	if got := taskStatus(t, jobs, taskID); got != "SUCCESS" {
		t.Fatalf("задача %s", got)
	}
	var points int
	if err := jobs.Scheduler.DB.QueryRow(
		`SELECT COUNT(*) FROM R_RecoveryPoints WHERE task_ref = ?`, taskID).Scan(&points); err != nil {
		t.Fatal(err)
	}
	if points != 1 {
		t.Fatalf("точек у задачи %d", points)
	}
	if len(jobs.QueuedBackups()) != 0 {
		t.Fatal("после задачи источник остался в очереди")
	}
}

// Задача по требованию встаёт в полосу и ждёт текущую (v1.9); второе нажатие,
// пока первое в очереди, — отказ, а не вторая копия.
func TestBackupNowWaitsForLane(t *testing.T) {
	jobs, lane := onDemandEnv(t)

	lane.Lock() // идёт чужая задача
	taskID, err := jobs.StartBackup(context.Background(), "src-1")
	if err != nil {
		lane.Unlock()
		t.Fatal(err)
	}
	if got := jobs.QueuedBackups()["src-1"]; got != taskID {
		lane.Unlock()
		t.Fatalf("в очереди %q, ожидалась задача %s", got, taskID)
	}
	_, err = jobs.StartBackup(context.Background(), "src-1")
	lane.Unlock()
	if !errors.Is(err, ErrAlreadyQueued) {
		t.Fatalf("повторный запрос: %v, ожидался ErrAlreadyQueued", err)
	}

	jobs.Wait()
	if got := taskStatus(t, jobs, taskID); got != "SUCCESS" {
		t.Fatalf("задача %s", got)
	}
}

// Отказы — сразу и с причиной: оператор должен понять, почему копии не будет.
func TestBackupNowRefusals(t *testing.T) {
	ctx := context.Background()

	t.Run("не под защитой", func(t *testing.T) {
		jobs, _ := onDemandEnv(t)
		mustExec(t, jobs.Scheduler.DB, `UPDATE R_Sources SET active_policy_id = NULL, active_policy_version = NULL`)
		if _, err := jobs.StartBackup(ctx, "src-1"); !errors.Is(err, ErrNotProtected) {
			t.Fatalf("ошибка %v, ожидалась ErrNotProtected", err)
		}
	})
	t.Run("источник пропал", func(t *testing.T) {
		jobs, _ := onDemandEnv(t)
		mustExec(t, jobs.Scheduler.DB, `UPDATE R_Sources SET status = 'LOST'`)
		if _, err := jobs.StartBackup(ctx, "src-1"); !errors.Is(err, ErrSourceNotReady) {
			t.Fatalf("ошибка %v, ожидалась ErrSourceNotReady", err)
		}
	})
	t.Run("задача уже идёт", func(t *testing.T) {
		jobs, _ := onDemandEnv(t)
		mustExec(t, jobs.Scheduler.DB, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status)
		                                VALUES ('task-ночная','src-1','pol-1',1,'RUNNING')`)
		if _, err := jobs.StartBackup(ctx, "src-1"); !errors.Is(err, ErrTaskAlreadyRunning) {
			t.Fatalf("ошибка %v, ожидалась ErrTaskAlreadyRunning", err)
		}
	})
}

// Пока запрос ждал полосу, источник сняли с защиты — задача не начинается:
// RunNow перечитывает источник уже в полосе.
func TestBackupNowRechecksSourceInLane(t *testing.T) {
	jobs, lane := onDemandEnv(t)

	lane.Lock()
	taskID, err := jobs.StartBackup(context.Background(), "src-1")
	if err != nil {
		lane.Unlock()
		t.Fatal(err)
	}
	mustExec(t, jobs.Scheduler.DB, `UPDATE R_Sources SET active_policy_id = NULL, active_policy_version = NULL`)
	lane.Unlock()
	jobs.Wait()

	var n int
	if err := jobs.Scheduler.DB.QueryRow(
		`SELECT COUNT(*) FROM D_BackupTasks WHERE id = ?`, taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("задача началась у источника, снятого с защиты")
	}
}

// Остановка демона снимает с очереди ждущие задачи: строк задач они не
// оставляют, семафор источника не занимают.
func TestBackupNowDroppedOnShutdown(t *testing.T) {
	jobs, lane := onDemandEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	jobs.ctx = ctx

	lane.Lock()
	if _, err := jobs.StartBackup(context.Background(), "src-1"); err != nil {
		lane.Unlock()
		t.Fatal(err)
	}
	cancel()
	lane.Unlock()
	jobs.Wait()

	running, err := runningTask(context.Background(), jobs.Scheduler.DB, "src-1")
	if err != nil {
		t.Fatal(err)
	}
	if running != "" {
		t.Fatalf("после остановки осталась задача %s", running)
	}
}

// «Проверить сейчас» подтверждает свежую точку так же, как проход по расписанию.
func TestVerifyNowPromotesPoint(t *testing.T) {
	s := newVerifySetup(t, []byte("копия базы"), false, false)
	lane := &sync.Mutex{}
	s.verifier.Lane = lane
	jobs := NewOnDemand(context.Background(), &Scheduler{DB: s.db}, s.verifier)

	lane.Lock()
	if err := jobs.StartVerify(context.Background(), s.pointID); err != nil {
		lane.Unlock()
		t.Fatal(err)
	}
	err := jobs.StartVerify(context.Background(), s.pointID)
	lane.Unlock()
	if !errors.Is(err, ErrAlreadyQueued) {
		t.Fatalf("повторная проверка: %v, ожидался ErrAlreadyQueued", err)
	}
	jobs.Wait()

	if got := trustOf(t, s.db, s.pointID); got != TrustConfirmed {
		t.Fatalf("после проверки точка %s", got)
	}
}

// Вычищенную точку проверять нечего — отказ сразу.
func TestVerifyNowRefusesExpiredPoint(t *testing.T) {
	s := newVerifySetup(t, []byte("копия базы"), false, false)
	mustExec(t, s.db, `UPDATE R_RecoveryPoints SET artifact_state = 'EXPIRED' WHERE id = ?`, s.pointID)
	jobs := NewOnDemand(context.Background(), &Scheduler{DB: s.db}, s.verifier)

	if err := jobs.StartVerify(context.Background(), s.pointID); !errors.Is(err, ErrPointNotVerifiable) {
		t.Fatalf("ошибка %v, ожидалась ErrPointNotVerifiable", err)
	}
	if err := jobs.StartVerify(context.Background(), "нет-такой"); !errors.Is(err, ErrPointNotFound) {
		t.Fatalf("ошибка %v, ожидалась ErrPointNotFound", err)
	}
}

// Следующий слот считается от последней удачной копии в поясе политики.
func TestNextRunFromLastSuccess(t *testing.T) {
	src := ProtectedSource{
		CronSchedule:  "0 3 * * *",
		Timezone:      "Europe/Moscow",
		PolicyCreated: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
	}
	src.LastSuccessAt.Valid = true
	src.LastSuccessAt.Time = time.Date(2026, 7, 14, 11, 0, 0, 0, time.UTC) // 14:00 МСК

	next, err := NextRun(src)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC) // 03:00 МСК
	if !next.Equal(want) {
		t.Fatalf("следующий слот %s, ожидался %s", next.UTC(), want)
	}
}

// Задача, оборванная падением демона, закрывается на старте: иначе строка
// RUNNING навсегда заняла бы семафор источника (инв. 22, v1.9).
func TestSweepInterruptedFreesSemaphore(t *testing.T) {
	db := openDB(t)
	mustExec(t, db, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status)
	                 VALUES ('task-оборванная','src-1','pol-1',1,'RUNNING')`)

	report, err := SweepInterrupted(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Backups) != 1 || report.Backups[0] != "src-1" {
		t.Fatalf("отчёт: %+v", report)
	}

	var status, reason string
	if err := db.QueryRow(`SELECT status, step_log FROM D_BackupTasks WHERE id = 'task-оборванная'`).
		Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" || reason == "" {
		t.Fatalf("задача: статус %s, причина %q", status, reason)
	}
	running, err := runningTask(context.Background(), db, "src-1")
	if err != nil {
		t.Fatal(err)
	}
	if running != "" {
		t.Fatal("семафор источника остался занят")
	}
	var alerts int
	if err := db.QueryRow(`SELECT COUNT(*) FROM D_Alerts WHERE source_ref = 'src-1' AND alert_type = ?`,
		AlertBackupFailed).Scan(&alerts); err != nil {
		t.Fatal(err)
	}
	if alerts != 1 {
		t.Fatalf("алертов об оборванной копии %d", alerts)
	}
}
