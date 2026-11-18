package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// progressView — ход идущей задачи (v1.12).
type progressView struct {
	// Phase — copy | produce | upload | fetch | apply | restore (core.Phase*).
	Phase      string `json:"phase"`
	DoneBytes  int64  `json:"done_bytes"`
	TotalBytes int64  `json:"total_bytes,omitempty"`
	// Percent — не больше 99, пока задача идёт; нет оценки объёма — нет поля.
	Percent *int `json:"percent,omitempty"`
	// ETASeconds — сколько примерно осталось в текущей фазе.
	ETASeconds *int `json:"eta_seconds,omitempty"`
	// SpeedBps — средняя скорость фазы, байт/с: видно, насколько забит канал.
	SpeedBps *int64 `json:"speed_bps,omitempty"`
}

// progressOf — ход задачи копии или восстановления, если она идёт.
func (s *Server) progressOf(id string) *progressView {
	snap, ok := s.Progress.Get(id)
	if !ok {
		return nil
	}
	view := &progressView{Phase: snap.Phase, DoneBytes: snap.Done, TotalBytes: snap.Total}
	if pct, ok := snap.Percent(); ok {
		view.Percent = &pct
	}
	if eta, ok := snap.ETA(time.Now()); ok {
		secs := int(eta.Round(time.Second) / time.Second)
		view.ETASeconds = &secs
	}
	if speed, ok := snap.Speed(time.Now()); ok {
		view.SpeedBps = &speed
	}
	return view
}

// restoreView — документ восстановления глазами оператора.
type restoreView struct {
	ID              string        `json:"id"`
	PointID         string        `json:"point_id"`
	SourceID        string        `json:"source_id,omitempty"`
	SourceName      string        `json:"source_name,omitempty"`
	TargetCoord     string        `json:"target_coordinate"`
	TargetDatabase  string        `json:"target_database,omitempty"`
	ReplacementMode string        `json:"replacement_mode"`
	Initiator       string        `json:"initiator"`
	Status          string        `json:"status"`
	RecognizedType  string        `json:"recognized_type,omitempty"`
	Error           string        `json:"error,omitempty"`
	StartedAt       time.Time     `json:"started_at"`
	FinishedAt      *time.Time    `json:"finished_at,omitempty"`
	Progress        *progressView `json:"progress,omitempty"`
}

const (
	defaultRestoreLimit = 20
	maxRestoreLimit     = 200
)

// handleRestores — восстановления, новые первыми (v1.12).
func (s *Server) handleRestores(w http.ResponseWriter, r *http.Request) {
	limit := defaultRestoreLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "limit — положительное число")
			return
		}
		limit = min(n, maxRestoreLimit)
	}
	out, err := s.queryRestores(r.Context(), ` ORDER BY d.created_at DESC, d.rowid DESC LIMIT ?`, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRestoreStatus — один документ восстановления с ходом (v1.12).
func (s *Server) handleRestoreStatus(w http.ResponseWriter, r *http.Request) {
	out, err := s.queryRestores(r.Context(), ` WHERE d.id = ?`, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(out) == 0 {
		writeError(w, http.StatusNotFound, "восстановление не найдено")
		return
	}
	writeJSON(w, http.StatusOK, out[0])
}

func (s *Server) queryRestores(ctx context.Context, tail string, args ...any) ([]restoreView, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT d.id, d.point_ref, COALESCE(p.source_ref, ''), COALESCE(src.name, ''),
		        d.target_coordinate, d.replacement_mode, d.initiator_user, d.status,
		        COALESCE(d.recognized_type, ''), COALESCE(d.error, ''), d.created_at, d.finished_at
		   FROM D_Restores d
		   LEFT JOIN R_RecoveryPoints p ON p.id = d.point_ref
		   LEFT JOIN R_Sources src ON src.native_id = p.source_ref`+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []restoreView{}
	for rows.Next() {
		var (
			item     restoreView
			target   string
			finished sql.NullTime
		)
		if err := rows.Scan(&item.ID, &item.PointID, &item.SourceID, &item.SourceName,
			&target, &item.ReplacementMode, &item.Initiator, &item.Status,
			&item.RecognizedType, &item.Error, &item.StartedAt, &finished); err != nil {
			return nil, err
		}
		// Цель хранится JSON-ом {coordinate, database}: полиморфно по движку.
		var decoded struct {
			Coordinate string `json:"coordinate"`
			Database   string `json:"database"`
		}
		if err := json.Unmarshal([]byte(target), &decoded); err == nil {
			item.TargetCoord, item.TargetDatabase = decoded.Coordinate, decoded.Database
		} else {
			item.TargetCoord = target
		}
		item.StartedAt = item.StartedAt.UTC()
		item.FinishedAt = utcPtr(finished)
		if item.Status == "RUNNING" {
			item.Progress = s.progressOf(item.ID)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// errNoJobs — инстанс без исполнителя фоновых задач (RECOVERY, тесты).
var errNoJobs = errors.New("исполнитель фоновых задач не запущен")
