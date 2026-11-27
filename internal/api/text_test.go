package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// doRaw — запрос с телом как есть, без json.Marshal: так приходит кириллица
// из консоли не в UTF-8.
func (e *testEnv) doRaw(t *testing.T, method, path, token string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:51234"
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	e.http.ServeHTTP(rec, req)
	return rec
}

func countRows(t *testing.T, env *testEnv, query string, args ...any) int {
	t.Helper()
	var n int
	if err := env.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Тело не в UTF-8 — отказ, а не имя из вопросиков навсегда (v1.16):
// encoding/json молча заменил бы неверные байты на «�», а журнал намерений
// forward-only.
func TestBrokenTextRefused(t *testing.T) {
	env := newEnv(t, true)
	before := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`)

	cases := map[string][]byte{
		// «Папка» в cp1251 — так отправляет curl из консоли Windows.
		"cp1251":         append(append([]byte(`{"name":"`), 0xCF, 0xE0, 0xEF, 0xEA, 0xE0), []byte(`","plugin_type":"local","endpoint":{"path":"D:\\b"}}`)...),
		"готовый «�»":    []byte(`{"name":"� ��","plugin_type":"local","endpoint":{"path":"D:\\b"}}`),
		"экранированный": []byte(`{"name":"\ufffd\uFFFD","plugin_type":"local","endpoint":{"path":"D:\\b"}}`),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			rec := env.doRaw(t, http.MethodPost, "/api/v1/destinations", operatorToken, body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "UTF-8") {
				t.Fatalf("код %d: %s", rec.Code, rec.Body)
			}
		})
	}
	if after := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`); after != before {
		t.Fatalf("испорченный запрос попал в журнал: было %d, стало %d", before, after)
	}

	// Обычная кириллица в UTF-8 проходит.
	rec := env.do(t, http.MethodPost, "/api/v1/destinations", operatorToken,
		map[string]any{"name": "Папка стенда", "plugin_type": "local", "endpoint": map[string]string{"path": `D:\b`}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("кириллица в UTF-8: код %d: %s", rec.Code, rec.Body)
	}
}

// Переименование хранилища — намерение; скорость и адрес не теряются (v1.16).
func TestDestinationRename(t *testing.T) {
	env := newEnv(t, true)
	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/dst-1/throttle", operatorToken,
		map[string]any{"throttle_bps": 20_000_000}); rec.Code != http.StatusOK {
		t.Fatalf("скорость: код %d: %s", rec.Code, rec.Body)
	}

	rec := env.do(t, http.MethodPut, "/api/v1/destinations/dst-1/name", operatorToken, map[string]string{"name": "  Папка стенда  "})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	var (
		name string
		bps  int64
	)
	if err := env.db.QueryRow(`SELECT name, throttle_bps FROM R_Destinations WHERE id = 'dst-1'`).Scan(&name, &bps); err != nil {
		t.Fatal(err)
	}
	if name != "Папка стенда" || bps != 20_000_000 {
		t.Fatalf("после переименования: имя %q, скорость %d", name, bps)
	}
	if n := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal WHERE entity_id = 'dst-1' AND action = 'UPDATE'`); n != 2 {
		t.Fatalf("в журнале правок хранилища: %d, ожидалось 2 (скорость и имя)", n)
	}

	for _, tc := range []struct {
		path, token, name string
		code              int
	}{
		{"/api/v1/destinations/dst-1/name", operatorToken, "   ", http.StatusBadRequest},
		{"/api/v1/destinations/dst-нет/name", operatorToken, "Имя", http.StatusNotFound},
		{"/api/v1/destinations/dst-1/name", viewerToken, "Имя", http.StatusForbidden},
	} {
		if rec := env.do(t, http.MethodPut, tc.path, tc.token, map[string]string{"name": tc.name}); rec.Code != tc.code {
			t.Fatalf("%s %q: код %d, ожидался %d", tc.path, tc.name, rec.Code, tc.code)
		}
	}
}

// Квота хранилища меняется без пересоздания назначения: точки привязаны к нему,
// и пересоздание потеряло бы каталог (v1.32).
func TestDestinationQuota(t *testing.T) {
	env := newEnv(t, true)
	// Стенд засевает dst-1 с пустым описанием: для проверки нужен живой путь.
	if _, err := env.db.Exec(`INSERT INTO R_Destinations (id, name, plugin_type, connection_endpoint, capabilities_json)
		VALUES ('dst-quota','Папка квоты','local','{"path":"D:\\b"}','{}')`); err != nil {
		t.Fatal(err)
	}

	rec := env.do(t, http.MethodPut, "/api/v1/destinations/dst-quota/quota", operatorToken,
		map[string]any{"quota_bytes": int64(1) << 40})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	var endpoint string
	if err := env.db.QueryRow(`SELECT connection_endpoint FROM R_Destinations WHERE id = 'dst-quota'`).Scan(&endpoint); err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(endpoint), &cfg); err != nil {
		t.Fatal(err)
	}
	if got, _ := cfg["quota_bytes"].(float64); int64(got) != 1<<40 {
		t.Fatalf("квота не записалась: %s", endpoint)
	}
	// Путь назначения квота не трогает.
	if cfg["path"] == nil {
		t.Fatalf("путь назначения потерян: %s", endpoint)
	}
	// Ноль — снять квоту.
	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/dst-quota/quota", operatorToken,
		map[string]any{"quota_bytes": 0}); rec.Code != http.StatusOK {
		t.Fatalf("снятие квоты: код %d: %s", rec.Code, rec.Body)
	}
	if err := env.db.QueryRow(`SELECT connection_endpoint FROM R_Destinations WHERE id = 'dst-quota'`).Scan(&endpoint); err != nil {
		t.Fatal(err)
	}
	cfg = map[string]any{}
	if err := json.Unmarshal([]byte(endpoint), &cfg); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg["quota_bytes"]; ok {
		t.Fatalf("квота не снята: %s", endpoint)
	}

	for _, tc := range []struct {
		id    string
		token string
		quota int64
		code  int
	}{
		{"dst-quota", operatorToken, -1, http.StatusBadRequest},
		{"dst-нет", operatorToken, 1024, http.StatusNotFound},
		{"dst-quota", viewerToken, 1024, http.StatusForbidden},
	} {
		if rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+tc.id+"/quota", tc.token,
			map[string]any{"quota_bytes": tc.quota}); rec.Code != tc.code {
			t.Fatalf("%s квота %d: код %d, ожидался %d", tc.id, tc.quota, rec.Code, tc.code)
		}
	}
}

// Алиасы СУБД: настройка живёт намерением, ключи нормализуются, пустой адрес
// удаляет алиас, а не превращается в «ходить некуда» (v1.33).
func TestDBAliasesSetting(t *testing.T) {
	env := newEnv(t, true)

	if rec := env.do(t, http.MethodGet, "/api/v1/settings/db-aliases", operatorToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("чтение: код %d: %s", rec.Code, rec.Body)
	}
	rec := env.do(t, http.MethodPut, "/api/v1/settings/db-aliases", operatorToken, map[string]any{
		"aliases": map[string]string{
			" WIN-OLD-SQL ": "192.168.78.121:1433",
			"pg-local":      "",
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("запись: код %d: %s", rec.Code, rec.Body)
	}
	var got dbAliasesView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Source != "setting" || got.Aliases["win-old-sql"] != "192.168.78.121:1433" {
		t.Fatalf("алиасы не сохранились как ожидалось: %+v", got)
	}
	if _, ok := got.Aliases["pg-local"]; ok {
		t.Fatalf("пустой адрес не удалил алиас: %+v", got.Aliases)
	}
	// Настройка читается обратно тем же значением — она в журнале намерений.
	var read dbAliasesView
	back := env.do(t, http.MethodGet, "/api/v1/settings/db-aliases", operatorToken, nil)
	if err := json.Unmarshal(back.Body.Bytes(), &read); err != nil {
		t.Fatal(err)
	}
	if read.Aliases["win-old-sql"] != "192.168.78.121:1433" || read.Source != "setting" {
		t.Fatalf("чтение после записи: %+v", read)
	}

	// Записи только для просмотра не хватает прав.
	if rec := env.do(t, http.MethodPut, "/api/v1/settings/db-aliases", viewerToken,
		map[string]any{"aliases": map[string]string{"a": "b"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("наблюдатель пишет настройку: код %d", rec.Code)
	}
	// Адрес с пробелом — не адрес.
	if rec := env.do(t, http.MethodPut, "/api/v1/settings/db-aliases", operatorToken,
		map[string]any{"aliases": map[string]string{"a": "192.168.1.5 1433"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("адрес с пробелом принят: код %d", rec.Code)
	}
}

// Оператор видит, где СУБД и почему именно там: без этого «нет соединения» не
// отличить от «неверный адрес» (v1.33).
func TestSourcesShowDBResolution(t *testing.T) {
	env := newEnv(t, true)
	if _, err := env.db.Exec(`INSERT INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status, connection_db)
		VALUES ('s-loc','buh_local','CLIENT_SERVER','MSSQL','localhost:1433/buh_local','SQL','OK',
		        '{"server":"localhost","database":"buh_local","registry_host":"srv-1c"}')`); err != nil {
		t.Fatal(err)
	}

	rec := env.do(t, http.MethodGet, "/api/v1/sources", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	var out []struct {
		NativeID string `json:"native_id"`
		DB       *struct {
			AppServer string `json:"app_server"`
			Observed  string `json:"observed"`
			Resolved  string `json:"resolved"`
			Kind      string `json:"kind"`
			Problem   string `json:"problem"`
		} `json:"db"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, s := range out {
		if s.NativeID != "s-loc" {
			continue
		}
		found = true
		if s.DB == nil {
			t.Fatal("у клиент-серверной базы нет описания подключения")
		}
		if s.DB.Resolved != "srv-1c" || s.DB.Kind != "APP_SERVER" || s.DB.AppServer != "srv-1c" {
			t.Fatalf("разрешение адреса не то: %+v", *s.DB)
		}
		if s.DB.Observed != "localhost" {
			t.Fatalf("наблюдаемый адрес потерян: %+v", *s.DB)
		}
	}
	if !found {
		t.Fatal("источник не попал в выдачу")
	}
}
