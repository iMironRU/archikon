package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
)

// sourceRow — то, что обработчикам настроек нужно знать об источнике.
type sourceRow struct {
	Kind, Engine, Role, Status string
	Desired                    intent.SourceDesired
}

var errSourceNotFound = errors.New("источник не найден")

// loadSource читает источник и его текущее desired-состояние.
//
// Событие SourceDesired несёт desired-состояние ЦЕЛИКОМ (v1.3): поменять одно
// поле — значит прочитать текущее, поправить и записать всё. Иначе назначение
// политики стёрло бы настройки метода, а настройки — политику.
func (s *Server) loadSource(ctx context.Context, sourceID string) (sourceRow, error) {
	var (
		row           sourceRow
		policyID      sql.NullString
		policyVersion sql.NullInt64
		settings      sql.NullString
	)
	err := s.DB.QueryRowContext(ctx,
		`SELECT source_type, engine, role, status, active_policy_id, active_policy_version, method_settings
		   FROM R_Sources WHERE native_id = ?`, sourceID).Scan(
		&row.Kind, &row.Engine, &row.Role, &row.Status, &policyID, &policyVersion, &settings)
	if errors.Is(err, sql.ErrNoRows) {
		return row, errSourceNotFound
	}
	if err != nil {
		return row, fmt.Errorf("прочитать источник %s: %w", sourceID, err)
	}
	if policyID.Valid {
		id, version := policyID.String, int(policyVersion.Int64)
		row.Desired.ActivePolicyID, row.Desired.ActivePolicyVersion = &id, &version
	}
	if settings.Valid {
		row.Desired.MethodSettings = json.RawMessage(settings.String)
	}
	return row, nil
}

// MethodSettings — настройки метода, которые знает только оператор.
// Секретов здесь нет и быть не может: событие уходит в журнал намерений, в
// самобэкап и git-экспорт (инв. 15).
type MethodSettings struct {
	Staging *struct {
		SQLServerPath string `json:"sql_server_path"`
		LocalPath     string `json:"local_path"`
	} `json:"staging,omitempty"`
	Compression bool `json:"compression,omitempty"`
	// PgBinDir — где на машине Архикона лежат pg_dump/pg_restore (PostgreSQL).
	// Пусто — ищутся в PATH.
	PgBinDir    string `json:"pg_bin_dir,omitempty"`
	Relocations []struct {
		LogicalName string `json:"logical_name"`
		TargetPath  string `json:"target_path"`
	} `json:"relocations,omitempty"`
}

// handleMethodSettings задаёт настройки метода источника. Пустое тело ({}) —
// сбросить: для SQL Server на этой же машине staging выводится сам.
func (s *Server) handleMethodSettings(w http.ResponseWriter, r *http.Request) {
	var body MethodSettings
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать настройки: "+err.Error())
		return
	}
	if st := body.Staging; st != nil {
		if (st.SQLServerPath == "") != (st.LocalPath == "") {
			writeError(w, http.StatusBadRequest,
				"staging задаётся парой: куда пишет SQL Server (sql_server_path) и как это место видит Архикон (local_path)")
			return
		}
		if st.SQLServerPath == "" {
			body.Staging = nil
		}
	}

	sourceID := r.PathValue("id")
	row, err := s.loadSource(r.Context(), sourceID)
	if errors.Is(err, errSourceNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	raw, err := json.Marshal(body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	row.Desired.MethodSettings = raw
	if bytes.Equal(raw, []byte("{}")) {
		row.Desired.MethodSettings = nil
	}
	if err := s.recordIntent(r, intent.EntitySourceDesired, sourceID, intent.ActionUpdate, row.Desired); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("роль %s: настройки метода источника %s обновлены", roleOf(r.Context()), sourceID)
	writeJSON(w, http.StatusOK, map[string]any{"source_id": sourceID, "method_settings": body})
}

// handleSourceCredentials кладёт учётку бэкапа СУБД в секреты.
//
// Отдельная учётка с правом бэкапа (мастер §14), не 1С-овская. В журнал
// намерений не попадает (инв. 15), в ответ не возвращается.
func (s *Server) handleSourceCredentials(w http.ResponseWriter, r *http.Request) {
	var body struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать учётку")
		return
	}
	if body.User == "" {
		writeError(w, http.StatusBadRequest, "не задан логин")
		return
	}

	sourceID := r.PathValue("id")
	row, err := s.loadSource(r.Context(), sourceID)
	if errors.Is(err, errSourceNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if row.Kind != "CLIENT_SERVER" {
		writeError(w, http.StatusUnprocessableEntity, "учётка СУБД нужна только клиент-серверной базе")
		return
	}

	keyring, err := s.Instance.Keyring()
	if err != nil {
		writeError(w, http.StatusLocked, err.Error())
		return
	}
	raw, err := json.Marshal(body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := keyring.SaveSecret(r.Context(), crypto.ScopeDBBackup, sourceID, raw); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Логин в журнал API писать можно, пароль — никогда.
	s.logf("роль %s: учётка бэкапа источника %s задана (логин %s)", roleOf(r.Context()), sourceID, body.User)
	writeJSON(w, http.StatusOK, map[string]any{"source_id": sourceID, "credentials": "saved"})
}
