package api

import (
	"net/http"
	"strings"

	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/updates"
)

// handleUpdates — что известно о новых выпусках (docs/distribution.md §3).
//
// Служба только сообщает: манифест по адресу канала, сравнение версий, файл
// для скачивания. Ничего не качает и не ставит — ставит человек с UAC.
func (s *Server) handleUpdates(w http.ResponseWriter, r *http.Request) {
	if s.Updates == nil {
		writeError(w, http.StatusServiceUnavailable, "проверка обновлений не запущена")
		return
	}
	writeJSON(w, http.StatusOK, s.Updates.State())
}

// handleUpdatesCheck — проверить канал сейчас, не дожидаясь суток.
func (s *Server) handleUpdatesCheck(w http.ResponseWriter, r *http.Request) {
	if s.Updates == nil {
		writeError(w, http.StatusServiceUnavailable, "проверка обновлений не запущена")
		return
	}
	st := s.Updates.Check(r.Context())
	s.logf("роль %s: проверка канала обновлений: %s", roleOf(r.Context()), updatesWords(st))
	writeJSON(w, http.StatusOK, st)
}

// handleUpdatesSettings — адрес канала обновлений.
//
// Настройка инстанса (не окружение): у заказчика может быть своё зеркало, а
// закрытые контуры выключают проверку вовсе — пустой адрес и есть «выключено».
func (s *Server) handleUpdatesSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL string `json:"url"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать настройку: "+err.Error())
		return
	}
	body.URL = strings.TrimSpace(body.URL)
	if body.URL != "" && !strings.HasPrefix(body.URL, "https://") && !strings.HasPrefix(body.URL, "http://") {
		writeError(w, http.StatusBadRequest, "адрес канала — https://…/latest.json (для внутреннего зеркала допустим http://)")
		return
	}
	if s.Updates == nil {
		writeError(w, http.StatusServiceUnavailable, "проверка обновлений не запущена")
		return
	}
	if err := s.recordIntent(r, intent.EntityInstanceSetting, intent.SettingUpdates, intent.ActionUpdate,
		map[string]string{"url": body.URL}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	st := s.Updates.SetURL(body.URL)
	s.logf("роль %s: канал обновлений — %q", roleOf(r.Context()), body.URL)
	writeJSON(w, http.StatusOK, st)
}

// updatesWords — итог проверки одной строкой в журнал API.
func updatesWords(st updates.State) string {
	switch {
	case st.Error != "":
		return "ошибка: " + st.Error
	case st.Mode == updates.ModeOff:
		return "канал не настроен"
	case st.Available && st.Latest != nil:
		return "доступна версия " + st.Latest.Version
	case st.Latest != nil:
		return "последняя версия " + st.Latest.Version + ", обновление не нужно"
	default:
		return "нет данных"
	}
}
