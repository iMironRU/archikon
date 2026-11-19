package api

import (
	"database/sql"
	"net/http"
	"strings"
	"time"

	"github.com/archikon/archikon/internal/core"
)

// keepView — флаги хранения точки: в каких слотах GFS она числится.
type keepView struct {
	Daily   bool `json:"daily"`
	Weekly  bool `json:"weekly"`
	Monthly bool `json:"monthly"`
}

// catalogPoint — точка в каталоге.
type catalogPoint struct {
	ID          string    `json:"id"`
	SourceRef   string    `json:"source_ref"`
	SourceName  string    `json:"source_name,omitempty"`
	Class       string    `json:"class"`
	Key         string    `json:"artifact_key"`
	Size        int64     `json:"size_bytes"`
	TrustStatus string    `json:"trust_status"`
	State       string    `json:"artifact_state"`
	Restorable  bool      `json:"restorable"`
	CreatedAt   time.Time `json:"created_at"`
	// LastDeepVerifyAt — когда точку последний раз проверяли восстановлением.
	LastDeepVerifyAt *time.Time `json:"last_deep_verify_at,omitempty"`

	// Хранение (v1.13): флаги слотов, закрепление, заморозка и оценка срока.
	Keep   keepView `json:"keep"`
	Pinned bool     `json:"pinned"`
	Frozen bool     `json:"retention_frozen"`
	// KeepUntil — оценка, а не обещание: при регулярных копиях слот точки
	// выпадет из окна хранения к этому моменту (core.EstimateKeepUntil).
	KeepUntil *time.Time `json:"keep_until,omitempty"`
	// KeepReason — почему точка ещё жива, словами (v1.46). Пусто — кандидат
	// на истечение: ни один слот её не держит.
	KeepReason string `json:"keep_reason,omitempty"`
	// Хранилище точки (v1.15): откуда пойдёт восстановление.
	DestinationID   string `json:"destination_id"`
	DestinationName string `json:"destination_name,omitempty"`
	PluginType      string `json:"plugin_type"`

	// Как снят артефакт (v1.40): у файловых баз снимок тома crash-consistent.
	// Показывается при восстановлении, чтобы «после восстановления 1С просит
	// тестирование и исправление» не было неожиданностью.
	SnapshotMode  string `json:"snapshot_mode,omitempty"`
	SnapshotInUse bool   `json:"snapshot_in_use,omitempty"`
	SnapshotNote  string `json:"snapshot_note,omitempty"`
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	query := `SELECT c.id, c.source_ref, COALESCE(src.name, ''), c.class_type, c.artifact_key,
	                 c.artifact_size, c.trust_status, c.artifact_state, c.restorable, c.created_at,
	                 c.last_deep_verify_at, c.is_daily_keep, c.is_weekly_keep, c.is_monthly_keep,
	                 c.pinned, c.retention_frozen,
	                 COALESCE(pol.retention_preset, ''), COALESCE(pol.retention_gfs, ''),
	                 COALESCE(pol.timezone, ''),
	                 c.destination_ref, COALESCE(dst.name, ''), c.plugin_type,
	                 COALESCE(c.snapshot_mode, ''), COALESCE(c.snapshot_in_use, 0)
	            FROM V_Catalog c
	            LEFT JOIN R_Sources src ON src.native_id = c.source_ref
	            LEFT JOIN R_Destinations dst ON dst.id = c.destination_ref
	            LEFT JOIN D_BackupTasks t ON t.id = c.task_ref
	            LEFT JOIN R_Policies pol ON pol.id = t.policy_id AND pol.version = t.policy_version`
	var (
		where []string
		args  []any
	)
	if r.URL.Query().Get("restorable") == "true" {
		where = append(where, `c.restorable = 1`)
	}
	if source := r.URL.Query().Get("source_id"); source != "" {
		where = append(where, `c.source_ref = ?`)
		args = append(args, source)
	}
	if dest := r.URL.Query().Get("destination_id"); dest != "" {
		where = append(where, `c.destination_ref = ?`)
		args = append(args, dest)
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY c.created_at DESC LIMIT 200`

	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	out := []catalogPoint{}
	for rows.Next() {
		var (
			item                               catalogPoint
			restorable, daily, weekly, monthly int
			pinned, frozen                     int
			verified                           sql.NullTime
			preset, rawGFS, timezone           string
			snapshotMode                       string
			snapshotInUse                      int
		)
		if err := rows.Scan(&item.ID, &item.SourceRef, &item.SourceName, &item.Class, &item.Key,
			&item.Size, &item.TrustStatus, &item.State, &restorable, &item.CreatedAt,
			&verified, &daily, &weekly, &monthly, &pinned, &frozen,
			&preset, &rawGFS, &timezone,
			&item.DestinationID, &item.DestinationName, &item.PluginType,
			&snapshotMode, &snapshotInUse); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.Restorable = restorable == 1
		item.CreatedAt = item.CreatedAt.UTC()
		item.LastDeepVerifyAt = utcPtr(verified)
		item.Keep = keepView{Daily: daily == 1, Weekly: weekly == 1, Monthly: monthly == 1}
		item.Pinned, item.Frozen = pinned == 1, frozen == 1
		item.KeepReason = core.KeepReason(
			core.Keep{Daily: item.Keep.Daily, Weekly: item.Keep.Weekly, Monthly: item.Keep.Monthly},
			item.Pinned, item.Frozen)
		item.SnapshotMode, item.SnapshotInUse = snapshotMode, snapshotInUse == 1
		if snapshotMode != "" {
			item.SnapshotNote = core.SnapshotNote(core.SnapFacts{
				Mode: snapshotMode, InUse: snapshotInUse == 1,
			})
		}

		// Оценка срока — у живой незакреплённой: закреплённая хранится
		// бессрочно. У замороженной это не оценка, а календарь (v1.25).
		if item.State == "ALIVE" && !item.Pinned && preset != "" {
			if gfs, err := core.RetentionOf(preset, rawGFS); err == nil {
				loc, err := time.LoadLocation(orUTC(timezone))
				if err != nil {
					loc = time.UTC
				}
				keep := core.Keep{Daily: item.Keep.Daily, Weekly: item.Keep.Weekly, Monthly: item.Keep.Monthly}
				if until, ok := core.EstimateKeepUntil(item.CreatedAt, keep, gfs, loc); ok {
					at := until.UTC()
					item.KeepUntil = &at
				}
			}
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

func orUTC(tz string) string {
	if tz == "" {
		return "UTC"
	}
	return tz
}
