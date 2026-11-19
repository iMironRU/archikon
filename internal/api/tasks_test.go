package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/core"
)

// fakeJobs — исполнитель, который ничего не исполняет: API проверяем на
// переводе отказов ядра в коды ответа, саму очередь — в core.
type fakeJobs struct {
	backupErr error
	verifyErr error
	queued    map[string]string
	started   []string
}

func (f *fakeJobs) StartBackup(_ context.Context, sourceID string) (string, error) {
	if f.backupErr != nil {
		return "", f.backupErr
	}
	f.started = append(f.started, sourceID)
	return "task-по-требованию", nil
}

func (f *fakeJobs) StartVerify(context.Context, string) error { return f.verifyErr }

func (f *fakeJobs) QueuedBackups() map[string]string { return f.queued }

// Background выполняет работу сразу: тесту нужен итог, а не очередь.
func (f *fakeJobs) Background(fn func(ctx context.Context)) { fn(context.Background()) }

func TestBackupNowAccepted(t *testing.T) {
	env := newEnv(t, true)
	jobs := &fakeJobs{}
	env.server.Jobs = jobs
	seedSource(t, env.db, "src-1", "srv:1433/buh")

	rec := env.do(t, http.MethodPost, "/api/v1/sources/src-1/backup", operatorToken, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	if got := decode[map[string]string](t, rec)["task_id"]; got != "task-по-требованию" {
		t.Fatalf("ответ не назвал задачу: %q", got)
	}
	if len(jobs.started) != 1 {
		t.Fatalf("исполнителю передано %v", jobs.started)
	}

	// Наблюдатель смотрит, но не запускает (§12.4).
	rec = env.do(t, http.MethodPost, "/api/v1/sources/src-1/backup", viewerToken, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("наблюдатель: код %d, ожидался 403", rec.Code)
	}
}

// Отказ ядра — 409 с причиной: оператор должен понять, почему копии не будет.
func TestBackupNowRefusals(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code int
	}{
		{"не под защитой", core.ErrNotProtected, http.StatusConflict},
		{"источник не OK", fmt.Errorf("%w: статус LOST", core.ErrSourceNotReady), http.StatusConflict},
		{"задача идёт", core.ErrTaskAlreadyRunning, http.StatusConflict},
		{"сервер СУБД занят", core.ErrServerBusy, http.StatusConflict},
		{"уже в очереди", core.ErrAlreadyQueued, http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t, true)
			env.server.Jobs = &fakeJobs{backupErr: tc.err}
			seedSource(t, env.db, "src-1", "srv:1433/buh")

			rec := env.do(t, http.MethodPost, "/api/v1/sources/src-1/backup", operatorToken, nil)
			if rec.Code != tc.code {
				t.Fatalf("код %d, ожидался %d: %s", rec.Code, tc.code, rec.Body)
			}
			if decode[map[string]string](t, rec)["error"] == "" {
				t.Fatal("отказ без причины")
			}
		})
	}

	t.Run("нет источника", func(t *testing.T) {
		env := newEnv(t, true)
		env.server.Jobs = &fakeJobs{}
		rec := env.do(t, http.MethodPost, "/api/v1/sources/нет-такого/backup", operatorToken, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("код %d, ожидался 404", rec.Code)
		}
	})
	t.Run("без исполнителя", func(t *testing.T) {
		env := newEnv(t, true)
		seedSource(t, env.db, "src-1", "srv:1433/buh")
		rec := env.do(t, http.MethodPost, "/api/v1/sources/src-1/backup", operatorToken, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("код %d, ожидался 503", rec.Code)
		}
	})
}

func TestVerifyNowCodes(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code int
	}{
		{"принято", nil, http.StatusAccepted},
		{"нет точки", core.ErrPointNotFound, http.StatusNotFound},
		{"вычищена", core.ErrPointNotVerifiable, http.StatusConflict},
		{"уже в очереди", core.ErrAlreadyQueued, http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t, true)
			env.server.Jobs = &fakeJobs{verifyErr: tc.err}
			rec := env.do(t, http.MethodPost, "/api/v1/points/pt-1/verify", operatorToken, nil)
			if rec.Code != tc.code {
				t.Fatalf("код %d, ожидался %d: %s", rec.Code, tc.code, rec.Body)
			}
		})
	}
}

// История: новые первыми, у упавшей — причина, у удачной — точка.
func TestTasksHistory(t *testing.T) {
	env := newEnv(t, true)
	seedPointUnderPolicy(t, env.db, "pol-1") // task-1 SUCCESS → pt-1
	mustExecAPI(t, env, `UPDATE D_BackupTasks SET start_time = '2026-10-04 03:00:00', end_time = '2026-10-04 03:20:00', created_point_ref = 'pt-1'
	                      WHERE id = 'task-1'`)
	mustExecAPI(t, env, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status, start_time, end_time, step_log)
	                      VALUES ('task-2','src-1','pol-1',1,'FAILED','2026-10-05 03:00:00','2026-10-05 03:01:00',
	                              'pre-flight: нет места на назначении')`)

	rec := env.do(t, http.MethodGet, "/api/v1/tasks?source_id=src-1", viewerToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	tasks := decode[[]taskView](t, rec)
	if len(tasks) != 2 || tasks[0].ID != "task-2" || tasks[1].ID != "task-1" {
		t.Fatalf("порядок задач: %+v", tasks)
	}
	if tasks[0].Status != "FAILED" || tasks[0].Error == "" {
		t.Fatalf("упавшая задача без причины: %+v", tasks[0])
	}
	if tasks[1].PointID != "pt-1" || tasks[1].ArtifactKey == "" || tasks[1].SizeBytes != 100 {
		t.Fatalf("удачная задача без точки: %+v", tasks[1])
	}
	if tasks[1].EndedAt == nil || tasks[1].EndedAt.Sub(tasks[1].StartedAt) != 20*time.Minute {
		t.Fatalf("время задачи: %+v", tasks[1])
	}

	rec = env.do(t, http.MethodGet, "/api/v1/tasks?limit=0", viewerToken, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("limit=0: код %d, ожидался 400", rec.Code)
	}
}

// Ночью в списке источников видно главное: когда была последняя удачная
// копия, чем кончилась последняя задача, когда следующая и что в очереди.
func TestSourcesShowActivity(t *testing.T) {
	env := newEnv(t, true)
	env.server.Jobs = &fakeJobs{queued: map[string]string{"src-1": "task-ждёт"}}

	rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, policyBody("Классика", "0 3 * * *"))
	policyID := decode[map[string]any](t, rec)["id"].(string)
	seedPointUnderPolicy(t, env.db, policyID)
	mustExecAPI(t, env, `UPDATE D_BackupTasks SET start_time = '2026-10-04 03:00:00', end_time = '2026-10-04 03:20:00'
	                      WHERE id = 'task-1'`)
	mustExecAPI(t, env, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status, start_time, end_time, step_log)
	                      VALUES ('task-2','src-1',?,1,'FAILED','2026-10-05 03:00:00','2026-10-05 03:01:00','обрыв связи')`,
		policyID)
	mustExecAPI(t, env, `UPDATE R_Sources SET active_policy_id = ?, active_policy_version = 1 WHERE native_id = 'src-1'`,
		policyID)

	rec = env.do(t, http.MethodGet, "/api/v1/sources", viewerToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	type activity struct {
		NativeID      string     `json:"native_id"`
		LastSuccessAt *time.Time `json:"last_success_at"`
		NextRunAt     *time.Time `json:"next_run_at"`
		LastTask      *taskView  `json:"last_task"`
		Queued        bool       `json:"queued"`
	}
	sources := decode[[]activity](t, rec)
	if len(sources) != 1 {
		t.Fatalf("источники: %+v", sources)
	}
	src := sources[0]

	wantSuccess := time.Date(2026, 10, 4, 3, 20, 0, 0, time.UTC)
	if src.LastSuccessAt == nil || !src.LastSuccessAt.Equal(wantSuccess) {
		t.Fatalf("последняя удачная копия: %v, ожидалась %s", src.LastSuccessAt, wantSuccess)
	}
	if src.LastTask == nil || src.LastTask.ID != "task-2" || src.LastTask.Error != "обрыв связи" {
		t.Fatalf("последняя задача: %+v", src.LastTask)
	}
	// Слот 03:00 — от удачной копии, но задача по расписанию упала в 03:01:
	// повтор не раньше чем через час (v1.19), как у планировщика.
	wantNext := time.Date(2026, 10, 5, 4, 1, 0, 0, time.UTC)
	if src.NextRunAt == nil || !src.NextRunAt.Equal(wantNext) {
		t.Fatalf("следующий слот: %v, ожидался %s", src.NextRunAt, wantNext)
	}
	if !src.Queued {
		t.Fatal("очередь по требованию не видна")
	}
}

func mustExecAPI(t *testing.T, env *testEnv, query string, args ...any) {
	t.Helper()
	if _, err := env.db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// Каталог говорит, когда точку последний раз проверяли восстановлением, —
// временем, которое разберёт любой браузер, как бы его ни записали.
func TestCatalogShowsLastDeepVerify(t *testing.T) {
	for name, value := range map[string]any{
		"параметром": time.Date(2026, 10, 5, 3, 30, 0, 0, time.UTC),
		"SQLite":     "2026-10-05 03:30:00",
	} {
		t.Run(name, func(t *testing.T) {
			env := newEnv(t, true)
			seedPointUnderPolicy(t, env.db, "pol-1")
			mustExecAPI(t, env, `UPDATE R_RecoveryPoints SET last_deep_verify_at = ? WHERE id = 'pt-1'`, value)

			rec := env.do(t, http.MethodGet, "/api/v1/catalog", viewerToken, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("код %d: %s", rec.Code, rec.Body)
			}
			points := decode[[]struct {
				LastDeepVerifyAt *time.Time `json:"last_deep_verify_at"`
			}](t, rec)
			want := time.Date(2026, 10, 5, 3, 30, 0, 0, time.UTC)
			if len(points) != 1 || points[0].LastDeepVerifyAt == nil || !points[0].LastDeepVerifyAt.Equal(want) {
				t.Fatalf("каталог: %s", rec.Body)
			}
		})
	}
}

// Каталог отдаёт флаги хранения и оценку «хранится до» по схеме версии
// политики, снявшей точку (v1.13).
func TestCatalogShowsRetention(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, policyBody("Классика", "0 3 * * *"))
	policyID := decode[map[string]any](t, rec)["id"].(string)
	seedPointUnderPolicy(t, env.db, policyID)
	mustExecAPI(t, env, `UPDATE R_RecoveryPoints SET created_at = '2026-10-07 03:02:00',
	                      is_daily_keep = 1, is_weekly_keep = 1, is_monthly_keep = 0 WHERE id = 'pt-1'`)

	rec = env.do(t, http.MethodGet, "/api/v1/catalog?source_id=src-1", viewerToken, nil)
	points := decode[[]catalogPoint](t, rec)
	if len(points) != 1 {
		t.Fatalf("каталог: %s", rec.Body)
	}
	p := points[0]
	// Классика 7-4-12, пояс UTC: недельный слот с понедельника 5 октября + 4 недели.
	want := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	if !p.Keep.Daily || !p.Keep.Weekly || p.Keep.Monthly || p.KeepUntil == nil || !p.KeepUntil.Equal(want) {
		t.Fatalf("хранение: %+v, keep_until %v, ожидалось %s", p.Keep, p.KeepUntil, want)
	}
	if p.SourceName != "Бухгалтерия" {
		t.Fatalf("имя базы %q", p.SourceName)
	}

	mustExecAPI(t, env, `UPDATE R_RecoveryPoints SET pinned = 1 WHERE id = 'pt-1'`)
	rec = env.do(t, http.MethodGet, "/api/v1/catalog", viewerToken, nil)
	if pinned := decode[[]catalogPoint](t, rec)[0]; !pinned.Pinned || pinned.KeepUntil != nil {
		t.Fatalf("закреплённая точка: %+v", pinned)
	}
}

// Каталог говорит, в каком хранилище точка, и фильтрует по нему (v1.15).
func TestCatalogShowsDestination(t *testing.T) {
	env := newEnv(t, true)
	seedPointUnderPolicy(t, env.db, "pol-1")

	rec := env.do(t, http.MethodGet, "/api/v1/catalog", viewerToken, nil)
	points := decode[[]catalogPoint](t, rec)
	if len(points) != 1 || points[0].DestinationID != "dst-1" || points[0].DestinationName == "" || points[0].PluginType == "" {
		t.Fatalf("каталог: %s", rec.Body)
	}

	rec = env.do(t, http.MethodGet, "/api/v1/catalog?destination_id=dst-1", viewerToken, nil)
	if n := len(decode[[]catalogPoint](t, rec)); n != 1 {
		t.Fatalf("фильтр по своему хранилищу: %d точек", n)
	}
	rec = env.do(t, http.MethodGet, "/api/v1/catalog?destination_id=dst-нет", viewerToken, nil)
	if n := len(decode[[]catalogPoint](t, rec)); n != 0 {
		t.Fatalf("фильтр по чужому хранилищу: %d точек", n)
	}
}

// Фильтры экрана «Задачи» (v1.38): статус и окно по времени считаются на
// сервере, а не в браузере — иначе однажды «упавшие» покажут только тех, кто
// попал в первые 50 строк истории.
func TestTasksFilters(t *testing.T) {
	env := newEnv(t, true)
	seedPointUnderPolicy(t, env.db, "pol-1")
	mustExecAPI(t, env, `UPDATE D_BackupTasks SET start_time = datetime('now','-2 days'), status = 'SUCCESS' WHERE id = 'task-1'`)
	mustExecAPI(t, env, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status, start_time, step_log)
	                      VALUES ('task-old','src-1','pol-1',1,'FAILED', datetime('now','-40 days'), 'старый отказ')`)

	// За сутки успешная задача не попадает: она двухдневная.
	rec := env.do(t, http.MethodGet, "/api/v1/tasks?days=1", viewerToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	if got := decode[[]taskView](t, rec); len(got) != 0 {
		t.Fatalf("за сутки ожидалось 0 задач, получено %d", len(got))
	}

	// Упавшая 40 дней назад видна без окна и не видна в окне 30 дней.
	rec = env.do(t, http.MethodGet, "/api/v1/tasks?status=FAILED", viewerToken, nil)
	if got := decode[[]taskView](t, rec); len(got) != 1 || got[0].ID != "task-old" {
		t.Fatalf("фильтр по статусу: %+v", got)
	}
	rec = env.do(t, http.MethodGet, "/api/v1/tasks?status=FAILED&days=30", viewerToken, nil)
	if got := decode[[]taskView](t, rec); len(got) != 0 {
		t.Fatalf("окно 30 дней не отсекло старую задачу: %+v", got)
	}

	// Неверное окно — 400, а не «тихо без фильтра».
	rec = env.do(t, http.MethodGet, "/api/v1/tasks?days=0", viewerToken, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("days=0: код %d, ожидался 400", rec.Code)
	}
}
