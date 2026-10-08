package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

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

// handleRecoveryInitialize — новый экземпляр (v1.17): ключи под фразой
// оператора и первый токен оператора, без перезапуска демона.
//
// Фраза не сохраняется нигде — после перезапуска инстанс в LOCKED (§12.2).
// Токен — сначала: если ключи не заведутся, неиспользованный токен удаляем;
// наоборот (ключи есть, токена нет) войти было бы нечем.
func (s *Server) handleRecoveryInitialize(w http.ResponseWriter, r *http.Request) {
	if !s.requireRecovery(w) {
		return
	}
	var body struct {
		Passphrase string `json:"passphrase"`
		TokenName  string `json:"token_name"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	if len([]rune(body.Passphrase)) < minPassphraseRunes {
		writeError(w, http.StatusBadRequest, "passphrase — не короче 12 символов")
		return
	}
	name := strings.TrimSpace(body.TokenName)
	if name == "" {
		name = "первый вход"
	}
	if len([]rune(name)) > 64 {
		writeError(w, http.StatusBadRequest, "имя токена — до 64 символов")
		return
	}

	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	token := "ark_" + hex.EncodeToString(raw)
	id := uuid.NewString()
	if _, err := s.DB.ExecContext(r.Context(),
		`INSERT INTO S_ApiTokens (id, name, role, token_hash) VALUES (?,?,?,?)`,
		id, name, RoleOperator, hashToken(token)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.Instance.Initialize(r.Context(), body.Passphrase, s.KDF); err != nil {
		_, _ = s.DB.ExecContext(r.Context(), `DELETE FROM S_ApiTokens WHERE id = ?`, id)
		code := http.StatusInternalServerError
		if errors.Is(err, ErrNotClean) {
			code = http.StatusConflict
		}
		writeError(w, code, err.Error())
		return
	}
	s.logf("новый экземпляр: ключи заведены, выпущен первый токен оператора «%s»", name)
	writeJSON(w, http.StatusCreated, map[string]string{
		"token": token, "token_id": id, "token_name": name, "mode": s.Instance.Mode(),
	})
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

	// SFTP без ключа сервера — доверие при первом подключении и здесь: на
	// чистом инстансе сохранённого ключа нет (v1.20). Отпечаток — в ответе.
	endpoint, hostKey, err := runtime.PinHostKey(r.Context(), body.PluginType, body.Endpoint)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	body.Endpoint = endpoint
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

	writeJSON(w, http.StatusOK, map[string]any{"backups": backups, "host_key": hostKey})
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

	s.logf("DR: состояние восстановлено из %s, демон перезапускается", body.Key)
	// Ответ уйдёт раньше остановки: Shutdown дожидается идущих запросов.
	s.Instance.RequestRestart()
	writeJSON(w, http.StatusOK, map[string]string{
		"status": "восстановлено; Архикон перезапустится сам и попросит фразу",
	})
}
