package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/runtime"
	"time"
)

// handleDestinationQuota — квота хранилища (v1.32).
//
// Квоту оператор задаёт при создании назначения, а поменять её было нечем:
// приходилось пересоздавать назначение, а точки привязаны к нему (инв. 1) —
// каталог потерял бы копии. Меняется только quota_bytes в описании: адрес,
// путь и креды не трогаются. Это намерение с описанием назначения целиком,
// как у переименования и скорости.
func (s *Server) handleDestinationQuota(w http.ResponseWriter, r *http.Request) {
	var body struct {
		QuotaBytes int64 `json:"quota_bytes"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	if body.QuotaBytes < 0 {
		writeError(w, http.StatusBadRequest, "квота — неотрицательное число байт (0 — без квоты)")
		return
	}

	id := r.PathValue("id")
	d, err := s.loadDestination(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "хранилище не найдено")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	cfg := map[string]any{}
	if err := json.Unmarshal([]byte(d.endpoint), &cfg); err != nil {
		writeError(w, http.StatusInternalServerError, "описание назначения не разобрать: "+err.Error())
		return
	}
	if body.QuotaBytes == 0 {
		delete(cfg, "quota_bytes")
	} else {
		cfg["quota_bytes"] = body.QuotaBytes
	}
	endpoint, err := json.Marshal(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Описание проверяет тот же код, что при создании: кривое не сохраняем.
	if err := runtime.ValidateEndpoint(d.pluginType, endpoint); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.recordIntent(r, intent.EntityDestination, id, intent.ActionUpdate, d.intent(endpoint)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.Registry.Invalidate(id)

	// Замер по новой квоте: карточка хранилища сразу видит свободное место.
	rep := core.MeasureSpace(r.Context(), s.DB, s.Registry, id, time.Now())
	view := &spaceView{Unlimited: rep.Unlimited, Error: rep.Err, CheckedAt: rep.CheckedAt}
	if rep.Err == "" && !rep.Unlimited {
		view.FreeBytes, view.TotalBytes = &rep.Free, &rep.Total
	}
	s.logf("роль %s: квота хранилища %s = %d байт", roleOf(r.Context()), id, body.QuotaBytes)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "quota_bytes": body.QuotaBytes, "saved": true, "space": view,
	})
}
