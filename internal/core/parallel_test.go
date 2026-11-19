package core

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/store"
)

func openSchedDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// seededSource — источник с политикой и координатой; ровно столько, сколько
// нужно планировщику, чтобы принять решение о запуске.
func seededSource(t *testing.T, db *sql.DB, id, coordinate string, parallel int) {
	seededSourceUnder(t, db, id, coordinate, "pol-"+id, parallel)
}

// seededSourceUnder — источник под заданной политикой: предел параллельности
// считается по политике, и проверять его надо на общей.
func seededSourceUnder(t *testing.T, db *sql.DB, id, coordinate, policyID string, parallel int) {
	t.Helper()
	if _, err := db.Exec(
		`INSERT OR IGNORE INTO R_Policies (id, version, name, is_active, cron_schedule, timezone,
		                         method_class, retention_preset, retention_gfs, verification_rules,
		                         encryption_enabled, naming_template, destinations_json,
		                         channels_json, max_parallel)
		 VALUES (?, 1, ?, 1, '0 3 * * *', 'UTC', 'PHYSICAL', 'gfs', '{"daily":7,"weekly":4,"monthly":6}',
		         '{}', 0, '{base}', '[]', '[]', ?)`, policyID, policyID, parallel); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO R_Sources (native_id, name, source_type, engine, normalized_coordinate,
		                        coordinate_form, status, data_category, active_policy_id, active_policy_version)
		 VALUES (?, ?, 'CLIENT_SERVER', 'MSSQL', ?, 'SQL', 'OK', 'ACCOUNTING', ?, 1)`,
		id, id, coordinate, policyID); err != nil {
		t.Fatal(err)
	}
}

func seedRunningTask(t *testing.T, db *sql.DB, taskID, sourceID string) {
	t.Helper()
	policyID := "pol-" + sourceID
	if _, err := db.Exec(
		`INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status, start_time)
		 VALUES (?, ?, ?, 1, 'RUNNING', ?)`, taskID, sourceID, policyID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}

// Два экземпляра СУБД — две копии; один экземпляр — очередь (v1.45).
func TestCanStartSerializesPerServer(t *testing.T) {
	db := openSchedDB(t)
	sched := &Scheduler{DB: db, Now: time.Now}
	ctx := context.Background()

	seededSource(t, db, "a", "srv-a\\inst:1433/one", 4)
	seededSource(t, db, "b", "srv-a\\inst:1433/two", 4)
	seededSource(t, db, "c", "srv-b:1433/three", 4)
	seedRunningTask(t, db, "task-a", "a")

	ok, why, err := sched.canStart(ctx, ProtectedSource{NativeID: "b", Coordinate: "srv-a\\inst:1433/two", Engine: "MSSQL", MaxParallel: 4})
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("вторая база того же экземпляра СУБД пущена одновременно")
	}
	if !strings.Contains(why, "SRV-A") {
		t.Fatalf("причина без имени сервера: %q", why)
	}

	ok, why, err = sched.canStart(ctx, ProtectedSource{NativeID: "c", Coordinate: "srv-b:1433/three", Engine: "MSSQL", MaxParallel: 4})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("другой экземпляр СУБД не пущен: %s", why)
	}
}

// Предел политики сильнее «другого сервера»: даже разные серверы не обгоняют
// лимит, выставленный политикой.
func TestCanStartRespectsPolicyLimit(t *testing.T) {
	db := openSchedDB(t)
	sched := &Scheduler{DB: db, Now: time.Now}
	ctx := context.Background()

	seededSourceUnder(t, db, "a", "srv-a:1433/one", "pol-shared", 1)
	seededSourceUnder(t, db, "b", "srv-b:1433/two", "pol-shared", 1)
	// Задача идёт по той же политике — предел 1 должен остановить вторую.
	if _, err := db.Exec(
		`INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status, start_time)
		 VALUES ('task-a', 'a', 'pol-shared', 1, 'RUNNING', ?)`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	ok, why, err := sched.canStart(ctx, ProtectedSource{
		NativeID: "b", Coordinate: "srv-b:1433/two", Engine: "MSSQL",
		PolicyID: "pol-shared", PolicyVersion: 1, MaxParallel: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("при пределе 1 запущена вторая копия")
	}
	if !strings.Contains(why, "предел") && !strings.Contains(why, "SRV-B") {
		t.Fatalf("непонятная причина ожидания: %q", why)
	}

	// Тот же источник с пределом 2 — уже можно (сервер другой).
	ok, why, err = sched.canStart(ctx, ProtectedSource{
		NativeID: "b", Coordinate: "srv-b:1433/two", Engine: "MSSQL",
		PolicyID: "pol-shared", PolicyVersion: 1, MaxParallel: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("при пределе 2 не пущено: %s", why)
	}
}
