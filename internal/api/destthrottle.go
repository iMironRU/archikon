package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/archikon/archikon/internal/intent"
)

// minThrottleBPS — ниже 64 Кбит/с ограничение почти наверняка задано не в тех
// единицах (байты вместо бит, Мбит вместо бит): копия базы при такой скорости
// не доедет никогда, и лучше сказать это сразу.
const minThrottleBPS = 64_000

// throttleValue проверяет ограничение скорости (бит/с). 0 — без ограничения.
func throttleValue(bps int64) (*int64, error) {
	switch {
	case bps == 0:
		return nil, nil
	case bps < 0:
		return nil, errors.New("ограничение скорости не может быть отрицательным")
	case bps < minThrottleBPS:
		return nil, fmt.Errorf("ограничение %d бит/с меньше 64 Кбит/с — проверьте единицы (throttle_bps — биты в секунду)", bps)
	}
	return &bps, nil
}

// handleDestinationThrottle меняет ограничение скорости назначения.
//
// Ограничение — свойство транспорта, не политики (design-doc §1.2): оно одно на
// назначение и действует на заливку копий, самобэкап и чтение при проверке.
// Восстановление идёт без него. Правка — намерение: событие Destination несёт
// описание назначения целиком, поэтому прочие поля берутся текущими.
func (s *Server) handleDestinationThrottle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ThrottleBPS int64 `json:"throttle_bps"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	throttle, err := throttleValue(body.ThrottleBPS)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	id := r.PathValue("id")
	var (
		name, pluginType, endpoint, capabilities string
	)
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
		Name:         name,
		PluginType:   pluginType,
		Endpoint:     json.RawMessage(endpoint),
		Capabilities: json.RawMessage(capabilities),
		ThrottleBPS:  throttle,
	}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Плагин поднимается заново — уже с новой полосой.
	s.Registry.Invalidate(id)

	if throttle == nil {
		s.logf("роль %s: у назначения %s снято ограничение скорости", roleOf(r.Context()), id)
	} else {
		s.logf("роль %s: назначение %s ограничено %d бит/с", roleOf(r.Context()), id, *throttle)
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "throttle_bps": body.ThrottleBPS})
}
