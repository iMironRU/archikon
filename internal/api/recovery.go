package api

import (
	"encoding/json"
	"net/http"

	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/internal/selfbackup"
)

// Восстановление с нуля (§6.2). Эти пути открыты только в RECOVERY: на рабочем
// инстансе восстанавливать нечего, а на LOCKED — нужен passphrase, не DR.

// gateRecovery пускает только в режиме RECOVERY.
func (s *Server) requireRecovery(w http.ResponseWriter) bool {
	if s.Instance.Mode() != ModeRecovery {
		writeError(w, http.StatusConflict, "инстанс не в режиме RECOVERY: восстанавливать с нуля нечего")
		return false
	}
	return true
}

// handleBootstrap — шаг 0 DR: админ вручную вводит creds назначения.
//
// Ввод минует envelope сознательно (§6.2): иначе круг — creds лежат внутри
// самобэкапа, до которого без creds не добраться. Это единственное место, где
// creds приходят снаружи в открытом виде, и только в RECOVERY.
func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	if !s.requireRecovery(w) {
		return
	}

	var body struct {
		PluginType  string          `json:"plugin_type"`
		Endpoint    json.RawMessage `json:"endpoint"`
		Credentials json.RawMessage `json:"credentials"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}

	storage, err := runtime.BuildStorage(body.PluginType, body.Endpoint)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	backups, err := selfbackup.List(r.Context(), storage, body.Credentials)
	if err != nil {
		writeError(w, http.StatusBadGateway, "назначение недоступно: "+err.Error())
		return
	}

	// Запоминаем назначение для шага restore: второй раз creds вводить не нужно.
	s.Instance.SetRecovery(storage, body.Credentials)
	s.logf("DR-bootstrap: назначение %s, найдено самобэкапов %d", body.PluginType, len(backups))

	writeJSON(w, http.StatusOK, map[string]any{"backups": backups})
}

// handleRecoveryRestore — расшифровывает выбранный самобэкап в отдельный файл.
//
// Живое состояние не подменяем: файл, открытый процессом, на Windows заменить
// нельзя, а тихая замена под собой хрупка везде. Кладём рядом и просим
// перезапуститься — при старте демон подхватит восстановленное состояние.
func (s *Server) handleRecoveryRestore(w http.ResponseWriter, r *http.Request) {
	if !s.requireRecovery(w) {
		return
	}
	if s.Instance.RestoredPath == "" {
		writeError(w, http.StatusInternalServerError, "путь восстановления не настроен")
		return
	}

	var body struct {
		Key        string `json:"key"`
		Passphrase string `json:"passphrase"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	if body.Key == "" || body.Passphrase == "" {
		writeError(w, http.StatusBadRequest, "нужны key и passphrase")
		return
	}

	storage, creds, ok := s.Instance.Recovery()
	if !ok {
		writeError(w, http.StatusConflict, "сначала bootstrap: назначение не введено")
		return
	}

	if err := selfbackup.Restore(r.Context(), storage, creds, body.Key, body.Passphrase, s.Instance.RestoredPath); err != nil {
		// Неверная passphrase и битый архив приходят сюда одинаково — не
		// разделяем, чтобы не подсказывать подбору.
		writeError(w, http.StatusUnauthorized, "не удалось восстановить: неверная passphrase или битый архив")
		return
	}

	s.logf("DR: состояние восстановлено из %s, требуется перезапуск", body.Key)
	writeJSON(w, http.StatusOK, map[string]string{
		"status": "восстановлено; перезапустите демон для загрузки состояния",
	})
}
