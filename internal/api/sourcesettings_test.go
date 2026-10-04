package api

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/pkg/sdk"
)

func methodSettingsOf(t *testing.T, db *sql.DB, sourceID string) string {
	t.Helper()
	var settings sql.NullString
	if err := db.QueryRow(`SELECT method_settings FROM R_Sources WHERE native_id = ?`, sourceID).Scan(&settings); err != nil {
		t.Fatal(err)
	}
	return settings.String
}

// Учётка бэкапа уходит в секреты под мастер-ключ — не в журнал намерений и не
// в ответ API (инв. 15, мастер §14).
func TestSourceCredentialsStayInSecrets(t *testing.T) {
	env := newEnv(t, true)
	seedProtectable(t, env.db, "src-sql", "CLIENT_SERVER", "MSSQL", "ORIGINAL", "OK")

	rec := env.do(t, http.MethodPut, "/api/v1/sources/src-sql/credentials", operatorToken,
		map[string]string{"user": "archikon_backup", "password": "секрет-пароль"})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "секрет-пароль") {
		t.Fatal("пароль вернулся в ответе")
	}

	raw, err := env.keys.Secret(t.Context(), crypto.ScopeDBBackup, "src-sql")
	if err != nil || !strings.Contains(string(raw), "archikon_backup") {
		t.Fatalf("учётка не легла в секреты: %v", err)
	}
	var leaked int
	_ = env.db.QueryRow(`SELECT COUNT(*) FROM S_IntentJournal WHERE payload LIKE '%секрет-пароль%'`).Scan(&leaked)
	if leaked != 0 {
		t.Fatal("пароль попал в журнал намерений")
	}

	list := decode[[]map[string]any](t, env.do(t, http.MethodGet, "/api/v1/sources", operatorToken, nil))
	if list[0]["has_credentials"] != true {
		t.Fatal("список источников не показывает, что учётка задана")
	}
	if strings.Contains(env.do(t, http.MethodGet, "/api/v1/sources", operatorToken, nil).Body.String(), "секрет") {
		t.Fatal("пароль виден в списке источников")
	}
}

func TestCredentialsOnlyForClientServer(t *testing.T) {
	env := newEnv(t, true)
	seedProtectable(t, env.db, "src-file", "FILE", "NONE", "ORIGINAL", "OK")
	rec := env.do(t, http.MethodPut, "/api/v1/sources/src-file/credentials", operatorToken,
		map[string]string{"user": "u", "password": "p"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("учётка СУБД принята для файловой базы: код %d", rec.Code)
	}
}

// Событие SourceDesired несёт состояние целиком: назначение политики не должно
// стирать настройки метода, а настройки — политику.
func TestMethodSettingsAndPolicyDoNotOverwriteEachOther(t *testing.T) {
	env := newEnv(t, true)
	env.server.Methods = stubMethods
	seedProtectable(t, env.db, "src-sql", "CLIENT_SERVER", "MSSQL", "ORIGINAL", "OK")
	policyID := createPolicy(t, env, sdk.ClassPhysical, []string{"dst-1"})

	settings := map[string]any{
		"staging": map[string]string{"sql_server_path": `D:\backup`, "local_path": `\\srv-sql\backup`},
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/sources/src-sql/method-settings", operatorToken, settings); rec.Code != http.StatusOK {
		t.Fatalf("настройки: код %d: %s", rec.Code, rec.Body)
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/sources/src-sql/protection", operatorToken,
		map[string]any{"policy_id": policyID, "policy_version": 1}); rec.Code != http.StatusOK {
		t.Fatalf("защита: код %d: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(methodSettingsOf(t, env.db, "src-sql"), "srv-sql") {
		t.Fatal("назначение политики стёрло настройки метода")
	}

	settings["compression"] = true
	if rec := env.do(t, http.MethodPut, "/api/v1/sources/src-sql/method-settings", operatorToken, settings); rec.Code != http.StatusOK {
		t.Fatalf("настройки: код %d: %s", rec.Code, rec.Body)
	}
	if activePolicyOf(t, env.db, "src-sql") != policyID {
		t.Fatal("правка настроек сняла источник с защиты")
	}

	// Сброс — пустые настройки: для локального SQL Server staging выведется сам.
	if rec := env.do(t, http.MethodPut, "/api/v1/sources/src-sql/method-settings", operatorToken, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("сброс: код %d", rec.Code)
	}
	if got := methodSettingsOf(t, env.db, "src-sql"); got != "" {
		t.Fatalf("после сброса остались настройки %q", got)
	}
}

func TestHalfStagingRejected(t *testing.T) {
	env := newEnv(t, true)
	seedProtectable(t, env.db, "src-sql", "CLIENT_SERVER", "MSSQL", "ORIGINAL", "OK")
	rec := env.do(t, http.MethodPut, "/api/v1/sources/src-sql/method-settings", operatorToken,
		map[string]any{"staging": map[string]string{"sql_server_path": `D:\backup`}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("staging без local_path принят: код %d", rec.Code)
	}
	rec = env.do(t, http.MethodPut, "/api/v1/sources/src-sql/method-settings", operatorToken,
		map[string]any{"password": "секрет"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("неизвестное поле (секрет мимо секретов) принято: код %d", rec.Code)
	}
}
