package api

import (
	"fmt"
	"net/http"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/intent"
)

// Порог «давно нет копии» (v1.49).
//
// Проверка тишины в планировщике была, но порог был вбит в код (48 часов), и
// изменить его из интерфейса было нельзя. Восьмидневная пауза на стенде прошла
// незамеченной как раз потому, что о ней никто и никуда не говорил: служба
// стояла в LOCKED, а в LOCKED не работает даже проверка RPO.

const maxRPOHours = 24 * 365

func (s *Server) handleRPO(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method == http.MethodGet {
		hours, err := core.RPOHoursFromSettings(ctx, s.DB)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"hours":   hours,
			"default": int(core.DefaultRPO.Hours()),
			"effective": func() int {
				if hours > 0 {
					return hours
				}
				return int(core.DefaultRPO.Hours())
			}(),
		})
		return
	}

	var body struct {
		Hours int `json:"hours"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать настройку: "+err.Error())
		return
	}
	// 0 — вернуть значение по умолчанию; иначе разумные границы, чтобы
	// «1 час» не превращался в поток алертов, а «0 часов» — в их отсутствие.
	if body.Hours < 0 || body.Hours > maxRPOHours {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("часов должно быть от 0 (по умолчанию) до %d", maxRPOHours))
		return
	}
	if err := s.recordIntent(r, intent.EntityInstanceSetting, core.SettingRPOHours, intent.ActionUpdate,
		map[string]any{"hours": body.Hours}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO R_InstanceSettings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		core.SettingRPOHours, fmt.Sprintf("%d", body.Hours)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	effective := body.Hours
	if effective == 0 {
		effective = int(core.DefaultRPO.Hours())
	}
	s.logf("порог «нет копии» — %d ч", effective)
	writeJSON(w, http.StatusOK, map[string]any{"hours": body.Hours, "effective": effective})
}
