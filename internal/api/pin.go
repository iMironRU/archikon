package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/archikon/archikon/internal/intent"
)

// handlePointPin — закрепить точку как постоянный архив или снять
// закрепление (мастер §10.5, v1.25). Закреплённую ротация не трогает.
// Ручной pin — audit-факт: идёт через журнал намерений.
func (s *Server) handlePointPin(w http.ResponseWriter, r *http.Request) {
	var body intent.PointPin
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	id := r.PathValue("id")
	var state string
	err := s.DB.QueryRowContext(r.Context(),
		`SELECT artifact_state FROM R_RecoveryPoints WHERE id = ?`, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "точка не найдена")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if state != "ALIVE" {
		writeError(w, http.StatusConflict, "точка уже истекла — закреплять нечего")
		return
	}
	if err := s.recordIntent(r, intent.EntityPointPin, id, intent.ActionUpdate, body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	what := "закреплена"
	if !body.Pinned {
		what = "откреплена"
	}
	s.logf("роль %s: точка %s %s", roleOf(r.Context()), id, what)
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "pinned": body.Pinned})
}
