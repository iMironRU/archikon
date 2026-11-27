package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Доступ к панели из сети (v1.48): по умолчанию закрыт, открывается адресно.
func TestRemoteAccessGate(t *testing.T) {
	env := newEnv(t, true)

	// Сетевой клиент при выключенном доступе — 403 с объяснением.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
	req.RemoteAddr = "192.168.78.253:5000"
	rec := httptest.NewRecorder()
	env.http.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("сеть при выключенном доступе: код %d, ожидался 403: %s", rec.Code, rec.Body)
	}

	// Локальный клиент проходит всегда.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	rec = httptest.NewRecorder()
	env.http.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("локальный клиент: код %d: %s", rec.Code, rec.Body)
	}

	// Включаем доступ только для одного адреса.
	if code := env.do(t, http.MethodPut, "/api/v1/settings/remote", operatorToken,
		map[string]any{"enabled": true, "allow": []string{"192.168.78.253"}}).Code; code != http.StatusOK {
		t.Fatalf("включение доступа: код %d", code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
	req.RemoteAddr = "192.168.78.253:5000"
	rec = httptest.NewRecorder()
	env.http.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("разрешённый адрес: код %d: %s", rec.Code, rec.Body)
	}

	// Другой адрес той же подсети — нет.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
	req.RemoteAddr = "192.168.78.10:5000"
	rec = httptest.NewRecorder()
	env.http.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("чужой адрес: код %d, ожидался 403", rec.Code)
	}
}

// Подсеть в списке разрешённых работает как подсеть, а не как строка.
func TestRemoteAccessCIDR(t *testing.T) {
	env := newEnv(t, true)
	env.do(t, http.MethodPut, "/api/v1/settings/remote", operatorToken,
		map[string]any{"enabled": true, "allow": []string{"192.168.78.0/24"}})

	for addr, want := range map[string]int{
		"192.168.78.253:5000": http.StatusOK,
		"192.168.78.1:5000":   http.StatusOK,
		"192.168.79.5:5000":   http.StatusForbidden,
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
		req.RemoteAddr = addr
		rec := httptest.NewRecorder()
		env.http.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: код %d, ожидался %d", addr, rec.Code, want)
		}
	}
}

// Опечатка в адресе отсекается до записи: иначе доступ молча закроется.
func TestRemoteAccessValidatesAddresses(t *testing.T) {
	env := newEnv(t, true)
	for _, bad := range []string{"192.168.78", "192.168.78.0/33", "не-адрес"} {
		rec := env.do(t, http.MethodPut, "/api/v1/settings/remote", operatorToken,
			map[string]any{"enabled": true, "allow": []string{bad}})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%q: код %d, ожидался 400", bad, rec.Code)
		}
	}
}

// Выключение возвращает прежнее поведение: сеть снова видит 403.
func TestRemoteAccessDisable(t *testing.T) {
	env := newEnv(t, true)
	env.do(t, http.MethodPut, "/api/v1/settings/remote", operatorToken,
		map[string]any{"enabled": true, "allow": []string{"192.168.78.253"}})
	env.do(t, http.MethodPut, "/api/v1/settings/remote", operatorToken,
		map[string]any{"enabled": false})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
	req.RemoteAddr = "192.168.78.253:5000"
	rec := httptest.NewRecorder()
	env.http.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("после выключения: код %d, ожидался 403", rec.Code)
	}
}
