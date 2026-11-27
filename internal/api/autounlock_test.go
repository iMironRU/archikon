package api

import (
	"net/http"
	"runtime"
	"testing"
)

// Авторазблокировка (v1.49): без фразы хранить нечего, платформа без DPAPI —
// честный отказ, выключение работает всегда.
func TestAutoUnlockRequiresPassphrase(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPut, "/api/v1/settings/auto-unlock", operatorToken,
		map[string]any{"enabled": true})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("без фразы: код %d, ожидался 400: %s", rec.Code, rec.Body)
	}
}

func TestAutoUnlockUnsupportedPlatform(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("на Windows DPAPI есть — проверяется живой сборкой")
	}
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPut, "/api/v1/settings/auto-unlock", operatorToken,
		map[string]any{"enabled": true, "passphrase": "что-нибудь"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("не-Windows: код %d, ожидался 400: %s", rec.Code, rec.Body)
	}
}

func TestAutoUnlockDisableAlwaysWorks(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPut, "/api/v1/settings/auto-unlock", operatorToken,
		map[string]any{"enabled": false})
	if rec.Code != http.StatusOK {
		t.Fatalf("выключение: код %d: %s", rec.Code, rec.Body)
	}
	get := env.do(t, http.MethodGet, "/api/v1/settings/auto-unlock", operatorToken, nil)
	if get.Code != http.StatusOK {
		t.Fatalf("состояние: код %d", get.Code)
	}
}
