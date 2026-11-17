package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/archikon/archikon/internal/crypto"
)

// maxProtectBatch — сколько баз принимаем за один запрос.
//
// Предел нужен не из вредности: пакет пишет по намерению на источник, и
// запрос на 5000 баз держал бы соединение минутами, а оператор не понял бы,
// что именно не прошло. Сорок четыре базы одного клиента — обычный размер.
const maxProtectBatch = 500

// protectResult — итог по одной базе: пакет не откатывается целиком, потому что
// базы разные (движок, природа, состояние), и одна копия в списке не должна
// отменять приём остальных.
type protectResult struct {
	SourceID string `json:"source_id"`
	Name     string `json:"name,omitempty"`
	OK       bool   `json:"ok"`
	Method   string `json:"method,omitempty"`
	Error    string `json:"error,omitempty"`
}

// handleProtectBatch — массовый приём под защиту (v1.34).
//
// Зачем: у клиента 44 базы, и принимать их по одной — это 44 формы и 44 раза
// одна и та же учётка. Здесь оператор один раз выбирает политику и (по желанию)
// учётку СУБД, а получает отчёт по каждой базе: принята / почему нет.
//
// Учётка общая на весь пакет — обычный случай: один логин бэкапа на всю СУБД.
// Она сохраняется только тем базам, которые реально приняты, и только
// клиент-серверным: файловой базе учётка СУБД не нужна.
func (s *Server) handleProtectBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SourceIDs     []string `json:"source_ids"`
		PolicyID      string   `json:"policy_id"`
		PolicyVersion int      `json:"policy_version"`
		Credentials   *struct {
			User     string `json:"user"`
			Password string `json:"password"`
		} `json:"credentials,omitempty"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	if body.PolicyID == "" || body.PolicyVersion <= 0 {
		writeError(w, http.StatusBadRequest, "нужны policy_id и policy_version")
		return
	}
	// Убираем повторы: дважды принятая база — это два намерения об одном и том же.
	ids := make([]string, 0, len(body.SourceIDs))
	seen := map[string]bool{}
	for _, id := range body.SourceIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		writeError(w, http.StatusBadRequest, "не выбрано ни одной базы")
		return
	}
	if len(ids) > maxProtectBatch {
		writeError(w, http.StatusBadRequest, "слишком много баз за раз: не больше 500")
		return
	}

	var creds json.RawMessage
	if body.Credentials != nil && strings.TrimSpace(body.Credentials.User) != "" {
		raw, err := json.Marshal(map[string]string{
			"user":     strings.TrimSpace(body.Credentials.User),
			"password": body.Credentials.Password,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		creds = raw
	}

	ctx := r.Context()
	results := make([]protectResult, 0, len(ids))
	protected, failed := 0, 0
	for _, id := range ids {
		res := protectResult{SourceID: id}
		if name, err := s.sourceName(ctx, id); err == nil {
			res.Name = name
		}
		method, status, err := s.protectOne(ctx, id, body.PolicyID, body.PolicyVersion)
		if err != nil {
			res.Error = err.Error()
			failed++
			if status == http.StatusLocked {
				// Инстанс заблокирован — остальные базы ждёт та же судьба.
				results = append(results, res)
				writeJSON(w, http.StatusLocked, map[string]any{
					"protected": protected, "failed": failed + (len(ids) - len(results)),
					"results": results, "error": err.Error(),
				})
				return
			}
			results = append(results, res)
			continue
		}
		res.OK, res.Method = true, method
		if creds != nil && methodNeedsDBCreds(method) {
			if err := s.saveDBCreds(ctx, id, creds); err != nil {
				res.OK = false
				res.Error = "политика назначена, но учётка не сохранена: " + err.Error()
				failed++
				results = append(results, res)
				continue
			}
		}
		protected++
		results = append(results, res)
	}

	s.logf("роль %s: массовый приём под защиту политикой %s v%d: принято %d, отказов %d",
		roleOf(ctx), body.PolicyID, body.PolicyVersion, protected, failed)
	writeJSON(w, http.StatusOK, map[string]any{
		"protected": protected, "failed": failed, "results": results,
	})
}

// sourceName — имя базы для отчёта; отсутствие имени не мешает приёму.
func (s *Server) sourceName(ctx context.Context, sourceID string) (string, error) {
	var name string
	err := s.DB.QueryRowContext(ctx, `SELECT name FROM R_Sources WHERE native_id = ?`, sourceID).Scan(&name)
	return name, err
}

// methodNeedsDBCreds — нужна ли методу учётка СУБД. Файловой базе (снимок
// тома) она не нужна, и складывать ей секрет «на всякий случай» нельзя:
// в секретах должно лежать только то, что используется (инв. 15).
func methodNeedsDBCreds(method string) bool {
	return method == "mssql_native" || method == "pg_dump"
}

// saveDBCreds — общая учётка пакета для одной базы, в секреты под мастер-ключ.
func (s *Server) saveDBCreds(ctx context.Context, sourceID string, creds json.RawMessage) error {
	keyring, err := s.Instance.Keyring()
	if err != nil {
		return errors.New("инстанс заблокирован: " + err.Error())
	}
	if err := keyring.SaveSecret(ctx, crypto.ScopeDBBackup, sourceID, creds); err != nil {
		return err
	}
	var who struct {
		User string `json:"user"`
	}
	_ = json.Unmarshal(creds, &who)
	// Логин в журнал писать можно, пароль — никогда.
	s.logf("роль %s: учётка бэкапа источника %s задана пакетом (логин %s)", roleOf(ctx), sourceID, who.User)
	return nil
}
