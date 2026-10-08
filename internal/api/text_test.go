package api

import (
	"bytes"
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
