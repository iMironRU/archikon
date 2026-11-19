package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/archikon/archikon/internal/core"
)

// Jobs — исполнитель задач по требованию оператора (core.OnDemand). Пусто —
// инстанс без него (RECOVERY, тесты): запросы получают 503.
type Jobs interface {
	StartBackup(ctx context.Context, sourceID string) (string, error)
	StartVerify(ctx context.Context, pointID string) error
	QueuedBackups() map[string]string
	// Background — работа вне полосы задач на жизни демона (восстановление, v1.12).
	Background(fn func(ctx context.Context))
}

// handleBackupNow — «снять сейчас» (v1.9). Ответ 202: копия идёт часами, а
// встаёт она в полосу задач за текущей. Отказы — сразу и с причиной.
func (s *Server) handleBackupNow(w http.ResponseWriter, r *http.Request) {
	if s.Jobs == nil {
		writeError(w, http.StatusServiceUnavailable, "исполнитель задач не запущен")
		return
	}
	sourceID := r.PathValue("id")
	var exists int
	if err := s.DB.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM R_Sources WHERE native_id = ?`, sourceID).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if exists == 0 {
		writeError(w, http.StatusNotFound, "источник не найден")
		return
	}

	taskID, err := s.Jobs.StartBackup(r.Context(), sourceID)
	switch {
	case err == nil:
		s.logf("роль %s: копия по требованию, источник %s, задача %s", roleOf(r.Context()), sourceID, taskID)
		writeJSON(w, http.StatusAccepted, map[string]string{"source_id": sourceID, "task_id": taskID})
	case errors.Is(err, core.ErrNotProtected),
		errors.Is(err, core.ErrSourceNotReady),
		errors.Is(err, core.ErrTaskAlreadyRunning),
		errors.Is(err, core.ErrServerBusy),
		errors.Is(err, core.ErrAlreadyQueued):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// handleVerifyNow — «проверить сейчас» (v1.9): shallow, затем deep. Итог —
// в trust_status точки и, при провале, в алерте.
func (s *Server) handleVerifyNow(w http.ResponseWriter, r *http.Request) {
	if s.Jobs == nil {
		writeError(w, http.StatusServiceUnavailable, "исполнитель задач не запущен")
		return
	}
	pointID := r.PathValue("id")
	err := s.Jobs.StartVerify(r.Context(), pointID)
	switch {
	case err == nil:
		s.logf("роль %s: проверка по требованию, точка %s", roleOf(r.Context()), pointID)
		writeJSON(w, http.StatusAccepted, map[string]string{"point_id": pointID})
	case errors.Is(err, core.ErrPointNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, core.ErrPointNotVerifiable), errors.Is(err, core.ErrAlreadyQueued):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// taskView — задача бэкапа глазами оператора.
type taskView struct {
	ID            string `json:"id"`
	SourceID      string `json:"source_id"`
	SourceName    string `json:"source_name,omitempty"`
	PolicyID      string `json:"policy_id"`
	PolicyVersion int    `json:"policy_version"`
	Status        string `json:"status"`
	// StartedBy — schedule (планировщик) или operator («снять сейчас»), v1.14.
	StartedBy string     `json:"started_by"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	// Error — причина отказа (step_log упавшей задачи).
	Error       string `json:"error,omitempty"`
	PointID     string `json:"point_id,omitempty"`
	ArtifactKey string `json:"artifact_key,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`

	// Progress — ход, пока задача идёт (v1.12).
	Progress *progressView `json:"progress,omitempty"`
}

const (
	defaultTaskLimit = 50
	maxTaskLimit     = 500
)

// handleTasks — история задач, новые первыми (v1.9).
func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	limit := defaultTaskLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "limit — положительное число")
			return
		}
		limit = min(n, maxTaskLimit)
	}

	// Фильтры экрана «Задачи» (v1.38): статус и окно по времени. Собираются
	// через AND, порядок не важен.
	var conds []string
	var args []any
	if source := r.URL.Query().Get("source_id"); source != "" {
		conds = append(conds, `t.source_ref = ?`)
		args = append(args, source)
	}
	if status := r.URL.Query().Get("status"); status != "" {
		for _, one := range strings.Split(status, ",") {
			if one = strings.TrimSpace(one); one != "" {
				conds = append(conds, `t.status = ?`)
				args = append(args, one)
			}
		}
	}
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > 365 {
			writeError(w, http.StatusBadRequest, "days — от 1 до 365")
			return
		}
		conds = append(conds, `t.start_time >= datetime('now', ?)`)
		args = append(args, fmt.Sprintf("-%d days", n))
	}
	filter := ""
	if len(conds) > 0 {
		filter = " WHERE " + strings.Join(conds, " AND ")
	}
	tasks, err := s.queryTasks(r.Context(), filter+` ORDER BY t.start_time DESC, t.rowid DESC LIMIT ?`,
		append(args, limit)...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

// queryTasks читает задачи вместе с созданной точкой; tail — WHERE/ORDER/LIMIT.
func (s *Server) queryTasks(ctx context.Context, tail string, args ...any) ([]taskView, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT t.id, t.source_ref, COALESCE(src.name, ''), t.policy_id, t.policy_version, t.status, t.started_by,
		        t.start_time, t.end_time, COALESCE(t.step_log, ''), COALESCE(t.created_point_ref, ''),
		        COALESCE(p.artifact_key, ''), COALESCE(p.artifact_size, 0)
		   FROM D_BackupTasks t
		   LEFT JOIN R_Sources src ON src.native_id = t.source_ref
		   LEFT JOIN R_RecoveryPoints p ON p.id = t.created_point_ref`+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []taskView{}
	for rows.Next() {
		var (
			task  taskView
			ended sql.NullTime
		)
		if err := rows.Scan(&task.ID, &task.SourceID, &task.SourceName, &task.PolicyID, &task.PolicyVersion,
			&task.Status, &task.StartedBy, &task.StartedAt, &ended, &task.Error, &task.PointID,
			&task.ArtifactKey, &task.SizeBytes); err != nil {
			return nil, err
		}
		task.StartedAt = task.StartedAt.UTC()
		if ended.Valid {
			at := ended.Time.UTC()
			task.EndedAt = &at
		}
		if task.Status == "RUNNING" {
			task.Progress = s.progressOf(task.ID)
		}
		out = append(out, task)
	}
	return out, rows.Err()
}

// sourceActivity — что GET /sources добавляет к источнику: последняя задача,
// последняя удачная копия, следующий слот расписания, очередь по требованию.
type sourceActivity struct {
	LastTask      map[string]taskView
	LastSuccessAt map[string]time.Time
	NextRunAt     map[string]time.Time
	Queued        map[string]string
}

func (s *Server) loadActivity(ctx context.Context) (sourceActivity, error) {
	act := sourceActivity{
		LastTask:      map[string]taskView{},
		LastSuccessAt: map[string]time.Time{},
		NextRunAt:     map[string]time.Time{},
		Queued:        map[string]string{},
	}

	last, err := s.queryTasks(ctx,
		` WHERE t.rowid IN (SELECT (SELECT t2.rowid FROM D_BackupTasks t2
		                             WHERE t2.source_ref = s2.native_id
		                             ORDER BY t2.start_time DESC, t2.rowid DESC LIMIT 1)
		                      FROM R_Sources s2)`)
	if err != nil {
		return act, err
	}
	for _, task := range last {
		act.LastTask[task.SourceID] = task
	}

	succeeded, err := s.queryTasks(ctx,
		` WHERE t.rowid IN (SELECT (SELECT t2.rowid FROM D_BackupTasks t2
		                             WHERE t2.source_ref = s2.native_id AND t2.status = 'SUCCESS'
		                             ORDER BY t2.end_time DESC, t2.rowid DESC LIMIT 1)
		                      FROM R_Sources s2)`)
	if err != nil {
		return act, err
	}
	for _, task := range succeeded {
		if task.EndedAt != nil {
			act.LastSuccessAt[task.SourceID] = *task.EndedAt
		}
	}

	// Следующий слот — как его видит планировщик: тот же отсчёт и тот же пояс.
	// Источнику не в статусе OK слот не показываем: планировщик его пропустит.
	protected, err := core.LoadProtectedSources(ctx, s.DB)
	if err != nil {
		return act, err
	}
	for _, src := range protected {
		if src.Status != "OK" {
			continue
		}
		next, err := core.NextRun(src)
		if err != nil {
			// Испорченное расписание — забота планировщика (он поднимет ошибку
			// задачи); список источников из-за него не ломаем.
			continue
		}
		act.NextRunAt[src.NativeID] = next.UTC()
	}

	if s.Jobs != nil {
		act.Queued = s.Jobs.QueuedBackups()
	}
	return act, nil
}
