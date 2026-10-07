package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/pkg/sdk"
)

// spaceView — замер места и доступа к хранилищу (v1.13).
type spaceView struct {
	FreeBytes  *int64 `json:"free_bytes,omitempty"`
	TotalBytes *int64 `json:"total_bytes,omitempty"`
	// Unlimited — квота не задана: место для Архикона не меряется.
	Unlimited bool `json:"unlimited"`
	// Error — замер не удался: это и есть «нет доступа».
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

func newSpaceView(checked time.Time, free, total sql.NullInt64, errText string) *spaceView {
	v := &spaceView{Error: errText, CheckedAt: checked.UTC()}
	switch {
	case errText != "":
	case free.Valid && total.Valid:
		v.FreeBytes, v.TotalBytes = &free.Int64, &total.Int64
	default:
		v.Unlimited = true
	}
	return v
}

// handleDestinationCheck — «проверить доступ» (v1.13): замер места сейчас.
// Ответ 200 и при неудаче: провал проверки — результат, а не ошибка запроса.
func (s *Server) handleDestinationCheck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var exists int
	if err := s.DB.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM R_Destinations WHERE id = ?`, id).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if exists == 0 {
		writeError(w, http.StatusNotFound, "хранилище не найдено")
		return
	}

	rep := core.MeasureSpace(r.Context(), s.DB, s.Registry, id, time.Now())
	view := &spaceView{Unlimited: rep.Unlimited, Error: rep.Err, CheckedAt: rep.CheckedAt}
	if rep.Err == "" && !rep.Unlimited {
		view.FreeBytes, view.TotalBytes = &rep.Free, &rep.Total
	}
	s.logf("роль %s: проверка доступа к хранилищу %s: %s", roleOf(r.Context()), id, okOr(rep.Err))
	writeJSON(w, http.StatusOK, map[string]any{"ok": rep.Err == "", "space": view})
}

// fittingClass — класс метода, которым базу этого движка вообще можно снять.
func fittingClass(engine string) string {
	switch engine {
	case "NONE":
		return sdk.ClassSnapshot
	case "MSSQL":
		return sdk.ClassPhysical
	case "POSTGRESQL":
		return sdk.ClassLogical
	}
	return ""
}

// handleSourceCheck — «проверить подключение» (v1.13): probe стратегии с
// учёткой из секретов — то, с чего начинается задача, но без копии.
func (s *Server) handleSourceCheck(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	source, err := s.loadSource(r.Context(), sourceID)
	if errors.Is(err, errSourceNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Под защитой — метод её политики; иначе — подходящий движку.
	class := fittingClass(source.Engine)
	if source.Desired.ActivePolicyID != nil {
		if err := s.DB.QueryRowContext(r.Context(),
			`SELECT method_class FROM R_Policies WHERE id = ? AND version = ?`,
			*source.Desired.ActivePolicyID, *source.Desired.ActivePolicyVersion).Scan(&class); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	method, methodName, err := s.Methods(source.Engine, class)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	conn, err := s.Connections(r.Context(), core.ProtectedSource{NativeID: sourceID, Engine: source.Engine})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := map[string]any{"method": methodName}
	probe, err := method.Probe(r.Context(), conn)
	switch {
	case err != nil:
		out["ok"], out["status"], out["reasons"] = false, "ERROR", []string{err.Error()}
	default:
		out["ok"], out["status"], out["reasons"] = probe.Status == sdk.ProbeOK, probe.Status, orEmptyList(probe.Reasons)
	}
	s.logf("роль %s: проверка подключения к источнику %s: %v", roleOf(r.Context()), sourceID, out["status"])
	writeJSON(w, http.StatusOK, out)
}

// alertView — алерт с квитированием.
type alertView struct {
	ID         string          `json:"id"`
	Class      string          `json:"class"`
	Type       string          `json:"type"`
	Severity   string          `json:"severity"`
	SourceRef  string          `json:"source_ref,omitempty"`
	SourceName string          `json:"source_name,omitempty"`
	Payload    json.RawMessage `json:"payload"`
	CreatedAt  time.Time       `json:"created_at"`
	// AckedAt / AckedBy — «увидел, занимаюсь» (v1.13). Governance квитируется,
	// но из списка не пропадает (инв. 26).
	AckedAt *time.Time `json:"acked_at,omitempty"`
	AckedBy string     `json:"acked_by,omitempty"`
}

// handleAlerts — алерты, новые первыми. Фильтры: class, severity, source_id,
// acked=true|false (v1.13).
func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var (
		where []string
		args  []any
	)
	for param, column := range map[string]string{"class": "a.alert_class", "severity": "a.severity", "source_id": "a.source_ref"} {
		if v := q.Get(param); v != "" {
			where = append(where, column+" = ?")
			args = append(args, v)
		}
	}
	switch q.Get("acked") {
	case "true":
		where = append(where, "k.alert_ref IS NOT NULL")
	case "false":
		where = append(where, "k.alert_ref IS NULL")
	case "":
	default:
		writeError(w, http.StatusBadRequest, "acked — true или false")
		return
	}

	query := `SELECT a.id, a.alert_class, a.alert_type, a.severity, COALESCE(a.source_ref, ''),
	                 COALESCE(src.name, ''), a.payload_json, a.created_at, k.acked_at, COALESCE(k.acked_by, '')
	            FROM D_Alerts a
	            LEFT JOIN R_Sources src ON src.native_id = a.source_ref
	            LEFT JOIN D_AlertAcks k ON k.alert_ref = a.id`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY a.created_at DESC LIMIT 200`

	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	out := []alertView{}
	for rows.Next() {
		var (
			item    alertView
			payload string
			acked   sql.NullTime
		)
		if err := rows.Scan(&item.ID, &item.Class, &item.Type, &item.Severity, &item.SourceRef,
			&item.SourceName, &payload, &item.CreatedAt, &acked, &item.AckedBy); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.Payload = json.RawMessage(payload)
		item.CreatedAt = item.CreatedAt.UTC()
		item.AckedAt = utcPtr(acked)
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAlertAck — «увидел, занимаюсь» (v1.13): отдельный факт рядом с
// алертом. Повторное квитирование ничего не меняет.
func (s *Server) handleAlertAck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var exists int
	if err := s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM D_Alerts WHERE id = ?`, id).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if exists == 0 {
		writeError(w, http.StatusNotFound, "алерт не найден")
		return
	}
	actor := s.actorName(r.Context())
	if _, err := s.DB.ExecContext(r.Context(),
		`INSERT INTO D_AlertAcks (alert_ref, acked_by) VALUES (?, ?) ON CONFLICT(alert_ref) DO NOTHING`,
		id, actor); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("алерт %s квитирован: %s", id, actor)
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "acked_by": actor})
}

// actorName — кто действует, словами: имя выпущенного токена или переменная
// окружения. Для отметок, которые читают люди (квитирование).
func (s *Server) actorName(ctx context.Context) string {
	id := tokenOf(ctx)
	if role, ok := strings.CutPrefix(id, envTokenPrefix); ok {
		return "ARCHIKON_TOKEN_" + strings.ToUpper(role)
	}
	var name string
	if err := s.DB.QueryRowContext(ctx, `SELECT name FROM S_ApiTokens WHERE id = ?`, id).Scan(&name); err == nil {
		return name
	}
	return roleOf(ctx)
}

func okOr(errText string) string {
	if errText == "" {
		return "доступ есть"
	}
	return errText
}

func orEmptyList(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
