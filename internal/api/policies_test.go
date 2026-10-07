package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/pkg/sdk"
)

// protectedUnder — источник MSSQL под политикой класса PHYSICAL.
func protectedUnder(t *testing.T, env *testEnv) string {
	t.Helper()
	env.server.Methods = stubMethods
	seedSource(t, env.db, "src-1", "srv:1433/buh")
	policyID := createPolicy(t, env, sdk.ClassPhysical, []string{"dst-1"})
	rec := env.do(t, http.MethodPut, "/api/v1/sources/src-1/protection", operatorToken,
		map[string]any{"policy_id": policyID, "policy_version": 1})
	if rec.Code != http.StatusOK {
		t.Fatalf("защита: код %d: %s", rec.Code, rec.Body)
	}
	return policyID
}

// Новая версия забирает источники политики: они остаются под защитой и
// снимаются уже по новой схеме (мастер §10.4, v1.10). Раньше источник
// оставался на погашенной версии и молча выпадал из планировщика.
func TestPolicyVersionKeepsSourcesProtected(t *testing.T) {
	env := newEnv(t, true)
	policyID := protectedUnder(t, env)

	body := policyBody("Долгая", "0 2 * * *")
	body["retention_preset"] = "LONG"
	rec := env.do(t, http.MethodPost, "/api/v1/policies/"+policyID+"/versions", operatorToken, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	res := decode[map[string]any](t, rec)
	if res["version"].(float64) != 2 || res["sources_moved"].(float64) != 1 {
		t.Fatalf("ответ: %v", res)
	}

	protected, err := core.LoadProtectedSources(context.Background(), env.db)
	if err != nil {
		t.Fatal(err)
	}
	if len(protected) != 1 || protected[0].PolicyVersion != 2 || protected[0].PolicyName != "Долгая" {
		t.Fatalf("под защитой: %+v", protected)
	}
}

// Версия, чей метод не подходит источнику политики, — отказ с именем
// источника (§8.5); прежняя версия остаётся действующей.
func TestPolicyVersionRefusesMisfitMethod(t *testing.T) {
	env := newEnv(t, true)
	policyID := protectedUnder(t, env)

	body := policyBody("Классика", "0 3 * * *")
	body["method_class"] = sdk.ClassLogical
	rec := env.do(t, http.MethodPost, "/api/v1/policies/"+policyID+"/versions", operatorToken, body)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("код %d, ожидался 422: %s", rec.Code, rec.Body)
	}
	if msg := decode[map[string]string](t, rec)["error"]; !strings.Contains(msg, "База src-1") {
		t.Fatalf("отказ не назвал источник: %q", msg)
	}

	var versions int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM R_Policies WHERE id = ?`, policyID).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != 1 {
		t.Fatalf("после отказа версий %d", versions)
	}
}

func TestPolicyVersionRefusesNoDestinations(t *testing.T) {
	env := newEnv(t, true)
	policyID := protectedUnder(t, env)

	body := policyBody("Классика", "0 3 * * *")
	body["destinations"] = []string{}
	rec := env.do(t, http.MethodPost, "/api/v1/policies/"+policyID+"/versions", operatorToken, body)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("код %d, ожидался 422: %s", rec.Code, rec.Body)
	}
}

// Расписание, пояс, retention и назначения проверяются при настройке, а не
// на тике планировщика (v1.10).
func TestPolicyValidation(t *testing.T) {
	cases := []struct {
		name   string
		change func(map[string]any)
		code   int
	}{
		{"кривой cron", func(b map[string]any) { b["cron_schedule"] = "каждую ночь" }, http.StatusBadRequest},
		{"неизвестный пояс", func(b map[string]any) { b["timezone"] = "Марс/Олимп" }, http.StatusBadRequest},
		{"неизвестный пресет", func(b map[string]any) { b["retention_preset"] = "ВЕЧНО" }, http.StatusBadRequest},
		{"своя схема без дневных", func(b map[string]any) {
			b["retention_preset"] = "CUSTOM"
			b["retention_gfs"] = map[string]int{"daily": 0, "weekly": 4, "monthly": 12}
		}, http.StatusBadRequest},
		{"неизвестный метод", func(b map[string]any) { b["method_class"] = "MAGIC" }, http.StatusBadRequest},
		{"нет имени", func(b map[string]any) { b["name"] = " " }, http.StatusBadRequest},
		{"чужое назначение", func(b map[string]any) { b["destinations"] = []string{"dst-нет"} }, http.StatusUnprocessableEntity},
		{"своя схема годится", func(b map[string]any) {
			b["retention_preset"] = "CUSTOM"
			b["retention_gfs"] = map[string]int{"daily": 10, "weekly": 0, "monthly": 6}
		}, http.StatusCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t, true)
			body := policyBody("Классика", "0 3 * * *")
			tc.change(body)
			rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, body)
			if rec.Code != tc.code {
				t.Fatalf("код %d, ожидался %d: %s", rec.Code, tc.code, rec.Body)
			}
		})
	}
}

// Список отдаёт версию целиком и последствия правки — их UI показывает до
// создания версии (мастер §10.4).
func TestPoliciesListShowsConsequences(t *testing.T) {
	env := newEnv(t, true)
	policyID := protectedUnder(t, env)
	seedPointUnderPolicy(t, env.db, policyID)

	rec := env.do(t, http.MethodGet, "/api/v1/policies", viewerToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	policies := decode[[]struct {
		ID               string         `json:"id"`
		RetentionGFS     map[string]int `json:"retention_gfs"`
		Encryption       bool           `json:"encryption_enabled"`
		CreatedAt        time.Time      `json:"created_at"`
		SourcesCount     int            `json:"sources_count"`
		AlivePointsCount int            `json:"alive_points_count"`
	}](t, rec)
	if len(policies) != 1 {
		t.Fatalf("политик %d", len(policies))
	}
	p := policies[0]
	if p.SourcesCount != 1 || p.AlivePointsCount != 1 {
		t.Fatalf("последствия: источников %d, точек %d", p.SourcesCount, p.AlivePointsCount)
	}
	if p.RetentionGFS["monthly"] != 12 || !p.Encryption || p.CreatedAt.IsZero() {
		t.Fatalf("версия не целиком: %+v", p)
	}
}

// У действующей версии — ближайший слот расписания (v1.13): «первая копия
// сегодня в 03:00» при выборе политики.
func TestPoliciesShowNextRun(t *testing.T) {
	env := newEnv(t, true)
	createPolicy(t, env, sdk.ClassPhysical, []string{"dst-1"})

	rec := env.do(t, http.MethodGet, "/api/v1/policies", viewerToken, nil)
	policies := decode[[]struct {
		NextRunAt *time.Time `json:"next_run_at"`
	}](t, rec)
	if len(policies) != 1 || policies[0].NextRunAt == nil {
		t.Fatalf("политики: %s", rec.Body)
	}
	next := policies[0].NextRunAt.UTC()
	if !next.After(time.Now()) || next.Hour() != 3 || next.Minute() != 0 {
		t.Fatalf("ближайший слот %s, ожидалось ближайшее 03:00 UTC", next)
	}
}

// История версий видит, сколько точек доживает по каждой версии (v1.15):
// точка, снятая первой версией, после второй остаётся за первой.
func TestPolicyVersionPointsCount(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, policyBody("Классика", "0 3 * * *"))
	policyID := decode[map[string]any](t, rec)["id"].(string)
	seedPointUnderPolicy(t, env.db, policyID)
	if rec := env.do(t, http.MethodPost, "/api/v1/policies/"+policyID+"/versions", operatorToken,
		policyBody("Классика", "0 4 * * *")); rec.Code != http.StatusCreated {
		t.Fatalf("новая версия: код %d: %s", rec.Code, rec.Body)
	}

	rec = env.do(t, http.MethodGet, "/api/v1/policies", viewerToken, nil)
	got := map[int][2]int{}
	for _, p := range decode[[]policyView](t, rec) {
		if p.ID == policyID {
			got[p.Version] = [2]int{p.AlivePointsCount, p.VersionPointsCount}
		}
	}
	if got[1] != [2]int{1, 1} || got[2] != [2]int{1, 0} {
		t.Fatalf("точки по версиям (всего, своих): %v", got)
	}
}
