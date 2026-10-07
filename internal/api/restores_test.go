package api

import (
	"errors"
	"net/http"
	"testing"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/pkg/sdk"
)

// Восстановление не держит запрос: 202 сразу, итог — в документе (v1.12).
// Здесь стратегии нет, и отказ должен лечь в документ с причиной.
func TestRestoreRunsInBackground(t *testing.T) {
	env := newEnv(t, true)
	env.server.Jobs = &fakeJobs{}
	env.server.Methods = func(string, string) (sdk.MethodStrategy, string, error) {
		return nil, "", errors.New("нет реализации для теста")
	}
	pointID := seedPointUnderPolicy(t, env.db, "pol-1")
	mustExecAPI(t, env, `UPDATE R_RecoveryPoints SET trust_status = 'CONFIRMED' WHERE id = ?`, pointID)

	rec := env.do(t, http.MethodPost, "/api/v1/restores", operatorToken, map[string]any{
		"point_id":          pointID,
		"target_coordinate": "srv:1433/buh_restored",
		"target_database":   "buh_restored",
		"replacement_mode":  sdk.ModeSafeNewInstance,
		"idempotency_key":   "key-bg",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("код %d, ожидался 202: %s", rec.Code, rec.Body)
	}
	restoreID := decode[map[string]string](t, rec)["restore_id"]
	if restoreID == "" {
		t.Fatal("ответ не назвал восстановление")
	}

	rec = env.do(t, http.MethodGet, "/api/v1/restores/"+restoreID, viewerToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("статус: код %d: %s", rec.Code, rec.Body)
	}
	got := decode[restoreView](t, rec)
	if got.Status != "FAILED" || got.Error == "" || got.FinishedAt == nil ||
		got.TargetDatabase != "buh_restored" || got.SourceID != "src-1" {
		t.Fatalf("документ: %+v", got)
	}

	rec = env.do(t, http.MethodGet, "/api/v1/restores", viewerToken, nil)
	if list := decode[[]restoreView](t, rec); len(list) != 1 || list[0].ID != restoreID {
		t.Fatalf("список восстановлений: %+v", list)
	}
	if rec := env.do(t, http.MethodGet, "/api/v1/restores/нет-такого", viewerToken, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("чужой id: код %d", rec.Code)
	}
}

// Без исполнителя фоновых задач документ навсегда остался бы «идёт» —
// отказ до проверок.
func TestRestoreWithoutJobsRefused(t *testing.T) {
	env := newEnv(t, true)
	pointID := seedPointUnderPolicy(t, env.db, "pol-1")
	rec := env.do(t, http.MethodPost, "/api/v1/restores", operatorToken, map[string]any{
		"point_id": pointID, "target_coordinate": "srv:1433/x", "target_database": "x",
		"replacement_mode": sdk.ModeSafeNewInstance, "idempotency_key": "key-1",
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("код %d, ожидался 503", rec.Code)
	}
}

// У идущей задачи в истории — ход: фаза, процент, остаток (v1.12).
func TestRunningTaskShowsProgress(t *testing.T) {
	env := newEnv(t, true)
	env.server.Progress = core.NewProgress()
	seedSource(t, env.db, "src-1", "srv:1433/buh")
	mustExecAPI(t, env, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status)
	                      VALUES ('task-run','src-1','pol-1',1,'RUNNING')`)
	meter := env.server.Progress.Start("task-run")
	meter.Phase(core.PhaseCopy, 1000)
	meter.Add(250)

	rec := env.do(t, http.MethodGet, "/api/v1/tasks", viewerToken, nil)
	tasks := decode[[]taskView](t, rec)
	if len(tasks) != 1 || tasks[0].Progress == nil {
		t.Fatalf("задачи: %s", rec.Body)
	}
	p := tasks[0].Progress
	if p.Phase != core.PhaseCopy || p.DoneBytes != 250 || p.TotalBytes != 1000 || p.Percent == nil || *p.Percent != 25 {
		t.Fatalf("ход: %+v", p)
	}
}
