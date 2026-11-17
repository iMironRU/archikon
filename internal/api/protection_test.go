package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"testing"

	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/pkg/sdk"
)

// Реестр, не зависящий от платформы прогона: файловая база берётся снимком,
// клиент-серверная MSSQL — BACKUP DATABASE, остальное — отказ.
func stubMethods(engine, class string) (sdk.MethodStrategy, string, error) {
	switch {
	case engine == "NONE" && class == sdk.ClassSnapshot:
		return nil, "vss", nil
	case engine == "MSSQL" && class == sdk.ClassPhysical:
		return nil, "mssql_native", nil
	}
	return nil, "", fmt.Errorf("%w: движок %s, класс %s", runtime.ErrNoMethod, engine, class)
}

func seedProtectable(t *testing.T, db *sql.DB, id, kind, engine, role, status string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO R_Sources
		(native_id, name, source_type, engine, role, normalized_coordinate, coordinate_form, status)
		VALUES (?, ?, ?, ?, ?, ?, 'LOCAL_PATH', ?)`,
		id, "База "+id, kind, engine, role, "d:/bases/"+id, status); err != nil {
		t.Fatal(err)
	}
}

func createPolicy(t *testing.T, env *testEnv, class string, dests []string) string {
	t.Helper()
	body := policyBody("Файловые", "0 3 * * *")
	body["method_class"] = class
	body["destinations"] = dests
	rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("создание политики: код %d, тело %s", rec.Code, rec.Body)
	}
	return decode[map[string]any](t, rec)["id"].(string)
}

func activePolicyOf(t *testing.T, db *sql.DB, sourceID string) string {
	t.Helper()
	var policy sql.NullString
	if err := db.QueryRow(`SELECT active_policy_id FROM R_Sources WHERE native_id = ?`, sourceID).Scan(&policy); err != nil {
		t.Fatal(err)
	}
	return policy.String
}

// Обнаруженную базу-оригинал берут под защиту назначением политики — и это
// намерение, а не правка проекции: оно должно лечь в журнал (инв. 13).
func TestProtectFileSourceWithSnapshotPolicy(t *testing.T) {
	env := newEnv(t, true)
	env.server.Methods = stubMethods
	seedProtectable(t, env.db, "src-file", "FILE", "NONE", "ORIGINAL", "OK")
	policyID := createPolicy(t, env, sdk.ClassSnapshot, []string{"dst-1"})

	rec := env.do(t, http.MethodPut, "/api/v1/sources/src-file/protection", operatorToken,
		map[string]any{"policy_id": policyID, "policy_version": 1})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	if got := decode[map[string]any](t, rec)["method"]; got != "vss" {
		t.Fatalf("ответ не назвал метод: %v", got)
	}
	if activePolicyOf(t, env.db, "src-file") != policyID {
		t.Fatal("политика не назначена")
	}
	var journaled int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM S_IntentJournal
		WHERE entity_type = 'SourceDesired' AND entity_id = 'src-file'`).Scan(&journaled); err != nil {
		t.Fatal(err)
	}
	if journaled != 1 {
		t.Fatal("назначение политики не записано в журнал намерений")
	}

	// Снятие с защиты — тоже намерение; точки при этом не трогаются (инв. 5).
	rec = env.do(t, http.MethodDelete, "/api/v1/sources/src-file/protection", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("снятие с защиты: код %d: %s", rec.Code, rec.Body)
	}
	if activePolicyOf(t, env.db, "src-file") != "" {
		t.Fatal("источник остался под защитой")
	}
}

// Несбыточная комбинация видна при настройке, а не в ночной задаче (§8.5).
func TestProtectRefusesImpossibleCombination(t *testing.T) {
	env := newEnv(t, true)
	env.server.Methods = stubMethods
	seedProtectable(t, env.db, "src-file", "FILE", "NONE", "ORIGINAL", "OK")
	seedProtectable(t, env.db, "src-copy", "FILE", "NONE", "COPY", "PARKED")

	physical := createPolicy(t, env, sdk.ClassPhysical, []string{"dst-1"})
	nowhere := createPolicy(t, env, sdk.ClassSnapshot, []string{})
	snapshot := createPolicy(t, env, sdk.ClassSnapshot, []string{"dst-1"})

	cases := []struct {
		name, source, policy string
		code                 int
	}{
		{"BACKUP DATABASE для файловой базы", "src-file", physical, http.StatusUnprocessableEntity},
		{"политика без назначений", "src-file", nowhere, http.StatusUnprocessableEntity},
		{"копия мимо усыновления", "src-copy", snapshot, http.StatusConflict},
		{"нет такого источника", "src-нет", snapshot, http.StatusNotFound},
		{"нет такой политики", "src-file", "pol-нет", http.StatusNotFound},
	}
	for _, tc := range cases {
		rec := env.do(t, http.MethodPut, "/api/v1/sources/"+tc.source+"/protection", operatorToken,
			map[string]any{"policy_id": tc.policy, "policy_version": 1})
		if rec.Code != tc.code {
			t.Fatalf("%s: код %d, ожидался %d: %s", tc.name, rec.Code, tc.code, rec.Body)
		}
		if decode[map[string]string](t, rec)["error"] == "" {
			t.Fatalf("%s: отказ без причины", tc.name)
		}
	}
	if activePolicyOf(t, env.db, "src-file") != "" || activePolicyOf(t, env.db, "src-copy") != "" {
		t.Fatal("после отказов политика всё же назначилась")
	}
}

func TestProtectRequiresOperator(t *testing.T) {
	env := newEnv(t, true)
	env.server.Methods = stubMethods
	seedProtectable(t, env.db, "src-file", "FILE", "NONE", "ORIGINAL", "OK")
	policyID := createPolicy(t, env, sdk.ClassSnapshot, []string{"dst-1"})

	rec := env.do(t, http.MethodPut, "/api/v1/sources/src-file/protection", viewerToken,
		map[string]any{"policy_id": policyID, "policy_version": 1})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("наблюдатель взял базу под защиту: код %d", rec.Code)
	}
}

// Массовый приём (v1.34): одна политика и одна учётка на пачку баз, отчёт по
// каждой. Одна несбыточная база не отменяет приём остальных — иначе оператор
// после каждой ошибки начинал бы заново.
func TestProtectBatch(t *testing.T) {
	env := newEnv(t, true)
	env.server.Methods = stubMethods
	seedProtectable(t, env.db, "sql-a", "CLIENT_SERVER", "MSSQL", "ORIGINAL", "OK")
	seedProtectable(t, env.db, "sql-b", "CLIENT_SERVER", "MSSQL", "ORIGINAL", "OK")
	seedProtectable(t, env.db, "copy-a", "CLIENT_SERVER", "MSSQL", "COPY", "PARKED")
	policyID := createPolicy(t, env, sdk.ClassPhysical, []string{"dst-1"})

	rec := env.do(t, http.MethodPost, "/api/v1/sources/protect", operatorToken, map[string]any{
		"source_ids":     []string{"sql-a", "sql-b", "copy-a", "нет-такой", "sql-a"},
		"policy_id":      policyID,
		"policy_version": 1,
		"credentials":    map[string]string{"user": "archikon_backup", "password": "секрет"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	body := decode[struct {
		Protected int             `json:"protected"`
		Failed    int             `json:"failed"`
		Results   []protectResult `json:"results"`
	}](t, rec)
	if body.Protected != 2 || body.Failed != 2 {
		t.Fatalf("итог пакета: принято %d, отказов %d (%+v)", body.Protected, body.Failed, body.Results)
	}
	// Повтор не удваивает работу: одна база — одно намерение.
	if len(body.Results) != 4 {
		t.Fatalf("результатов %d, ожидалось 4 (дубль схлопнут)", len(body.Results))
	}
	for _, id := range []string{"sql-a", "sql-b"} {
		if activePolicyOf(t, env.db, id) != policyID {
			t.Fatalf("%s не под защитой", id)
		}
		var secrets int
		if err := env.db.QueryRow(`SELECT COUNT(*) FROM S_Secrets WHERE owner_ref = ?`, id).Scan(&secrets); err != nil {
			t.Fatal(err)
		}
		if secrets != 1 {
			t.Fatalf("%s: учётка бэкапа не сохранена (секретов %d)", id, secrets)
		}
	}
	// Копия и несуществующая база — отказы с причиной, а не молчание.
	var copyErr, missingErr string
	for _, r := range body.Results {
		switch r.SourceID {
		case "copy-a":
			copyErr = r.Error
		case "нет-такой":
			missingErr = r.Error
		}
	}
	if copyErr == "" || missingErr == "" {
		t.Fatalf("отказы без причины: %+v", body.Results)
	}

	// Пустой список и наблюдатель — отказ целиком.
	if rec := env.do(t, http.MethodPost, "/api/v1/sources/protect", operatorToken, map[string]any{
		"source_ids": []string{}, "policy_id": policyID, "policy_version": 1,
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("пустой список: код %d", rec.Code)
	}
	if rec := env.do(t, http.MethodPost, "/api/v1/sources/protect", viewerToken, map[string]any{
		"source_ids": []string{"sql-a"}, "policy_id": policyID, "policy_version": 1,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("наблюдатель принимает базы: код %d", rec.Code)
	}
}

// Политика класса SNAPSHOT не годится SQL-базе: движок не тот. В пакете это
// отказ по конкретной базе, а не по всему запросу.
func TestProtectBatchWrongClass(t *testing.T) {
	env := newEnv(t, true)
	env.server.Methods = stubMethods
	seedProtectable(t, env.db, "sql-a", "CLIENT_SERVER", "MSSQL", "ORIGINAL", "OK")
	policyID := createPolicy(t, env, sdk.ClassSnapshot, []string{"dst-1"})

	rec := env.do(t, http.MethodPost, "/api/v1/sources/protect", operatorToken, map[string]any{
		"source_ids": []string{"sql-a"}, "policy_id": policyID, "policy_version": 1,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	body := decode[struct {
		Protected int             `json:"protected"`
		Failed    int             `json:"failed"`
		Results   []protectResult `json:"results"`
	}](t, rec)
	if body.Protected != 0 || body.Failed != 1 || body.Results[0].Error == "" {
		t.Fatalf("несовместимая политика принята: %+v", body)
	}
	if activePolicyOf(t, env.db, "sql-a") != "" {
		t.Fatal("источник остался под защитой после отказа")
	}
}
