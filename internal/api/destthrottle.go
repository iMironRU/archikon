package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/throttle"
)

// throttleValue проверяет обычное ограничение скорости (бит/с). 0 — без
// ограничения (в журнал уходит отсутствие значения).
func throttleValue(bps int64) (*int64, error) {
	if err := throttle.CheckBits(bps); err != nil {
		return nil, err
	}
	if bps == 0 {
		return nil, nil
	}
	return &bps, nil
}

// handleDestinationThrottle задаёт скорость назначения: обычное ограничение и
// расписание (v1.6, v1.7).
//
// Скорость — свойство транспорта, не политики (design-doc §1.2): одна на
// назначение, действует на заливку копий, самобэкап и чтение при проверке;
// восстановление идёт без неё. Правка — намерение: событие Destination несёт
// описание назначения целиком, поэтому прочие поля берутся текущими.
// Запрос задаёт скорость целиком: расписание не передано — его нет.
func (s *Server) handleDestinationThrottle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ThrottleBPS int64           `json:"throttle_bps"`
		Schedule    json.RawMessage `json:"schedule,omitempty"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	bps, err := throttleValue(body.ThrottleBPS)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sched, err := throttle.ParseSchedule(body.Schedule)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var schedRaw json.RawMessage
	if sched != nil {
		if schedRaw, err = json.Marshal(sched); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	id := r.PathValue("id")
	var name, pluginType, endpoint, capabilities string
	err = s.DB.QueryRowContext(r.Context(),
		`SELECT name, plugin_type, connection_endpoint, capabilities_json FROM R_Destinations WHERE id = ?`, id,
	).Scan(&name, &pluginType, &endpoint, &capabilities)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "назначение не найдено")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if err := s.recordIntent(r, intent.EntityDestination, id, intent.ActionUpdate, intent.Destination{
		Name:             name,
		PluginType:       pluginType,
		Endpoint:         json.RawMessage(endpoint),
		Capabilities:     json.RawMessage(capabilities),
		ThrottleBPS:      bps,
		ThrottleSchedule: schedRaw,
	}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Плагин поднимается заново — уже с новой полосой.
	s.Registry.Invalidate(id)

	windows := 0
	if sched != nil {
		windows = len(sched.Windows)
	}
	s.logf("роль %s: скорость назначения %s — обычная %d бит/с, окон расписания %d",
		roleOf(r.Context()), id, body.ThrottleBPS, windows)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "throttle_bps": body.ThrottleBPS, "throttle_schedule": schedRaw,
	})
}
