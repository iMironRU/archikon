package core

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/plugins/local"
	"github.com/archikon/archikon/pkg/sdk"
)

// readinessFixture — защищаемая база src-1 и самопроверка с заданным ответом probe.
func readinessFixture(t *testing.T, probe sdk.ProbeResult, probeErr error) (*sql.DB, *ReadinessMonitor, *string) {
	t.Helper()
	db := openDB(t)
	addPolicy(t, db, "pol-1", 1, "0 3 * * *", time.Now(), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)
	var gotClass string
	m := &ReadinessMonitor{
		DB: db,
		Methods: func(engine, class string) (sdk.MethodStrategy, string, error) {
			gotClass = class
			return &fakeMethod{probe: probe, probeErr: probeErr}, "mssql_native", nil
		},
		Connections: func(context.Context, ProtectedSource) (sdk.ConnectionInfo, error) { return sdk.ConnectionInfo{}, nil },
	}
	return db, m, &gotClass
}

func countAlerts(t *testing.T, db *sql.DB, typ string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM D_Alerts WHERE alert_type = ?`, typ).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Не готова — итог с причинами запомнен, алерт «копию снять не получится»
// раз в сутки, а не на каждом проходе (мастер §11.6, v1.18).
func TestReadinessRaisesOncePerDay(t *testing.T) {
	db, m, class := readinessFixture(t,
		sdk.ProbeResult{Status: sdk.ProbeDegraded, Reasons: []string{"не задана учётка бэкапа СУБД"}}, nil)

	for range 2 {
		reps, err := m.Pass(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(reps) != 1 || reps[0].OK() || reps[0].Method != "mssql_native" {
			t.Fatalf("итог: %+v", reps)
		}
	}
	if *class != sdk.ClassPhysical {
		t.Fatalf("проверяли классом %q, ожидался класс политики PHYSICAL", *class)
	}
	if n := countAlerts(t, db, AlertSourceNotReady); n != 1 {
		t.Fatalf("алертов %d, ожидался 1 за сутки", n)
	}
	var status, reasons string
	if err := db.QueryRow(`SELECT status, reasons_json FROM S_SourceReadiness WHERE source_ref = 'src-1'`).
		Scan(&status, &reasons); err != nil {
		t.Fatal(err)
	}
	if status != sdk.ProbeDegraded || reasons != `["не задана учётка бэкапа СУБД"]` {
		t.Fatalf("в регистре: %s %s", status, reasons)
	}
}

// Готова — без алерта; пропавшую базу не проверяем (про неё свой алерт).
func TestReadinessQuietWhenReadyAndSkipsLost(t *testing.T) {
	db, m, _ := readinessFixture(t, sdk.ProbeResult{Status: sdk.ProbeOK}, nil)
	reps, err := m.Pass(context.Background())
	if err != nil || len(reps) != 1 || !reps[0].OK() || countAlerts(t, db, AlertSourceNotReady) != 0 {
		t.Fatalf("готовая база: %+v, %v", reps, err)
	}

	mustExec(t, db, `UPDATE R_Sources SET status = 'LOST' WHERE native_id = 'src-1'`)
	if reps, _ := m.Pass(context.Background()); len(reps) != 0 {
		t.Fatalf("пропавшую базу проверили: %+v", reps)
	}
}

// Ошибка вызова probe (СУБД не отвечает) — тоже «не сможет», с причиной.
func TestReadinessProbeErrorIsNotReady(t *testing.T) {
	db, m, _ := readinessFixture(t, sdk.ProbeResult{}, errors.New("сервер СУБД не отвечает"))
	reps, err := m.Pass(context.Background())
	if err != nil || len(reps) != 1 || reps[0].Status != "ERROR" || reps[0].Reasons[0] != "сервер СУБД не отвечает" {
		t.Fatalf("ошибка probe: %+v, %v", reps, err)
	}
	if countAlerts(t, db, AlertSourceNotReady) != 1 {
		t.Fatal("ошибка probe не подняла алерт")
	}
}

// Замер места не удался — «хранилище недоступно», раз в сутки (v1.18).
func TestSpaceMonitorRaisesUnreachableOnce(t *testing.T) {
	db := openDB(t)
	plugin, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &SpaceMonitor{DB: db, Destinations: stubDestinations{quotaStub{StoragePlugin: plugin, err: errors.New("нет бакета test")}}}
	for range 2 {
		if _, err := m.Pass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := countAlerts(t, db, AlertStorageUnreachable); n != 1 {
		t.Fatalf("алертов о недоступности %d, ожидался 1", n)
	}
}
