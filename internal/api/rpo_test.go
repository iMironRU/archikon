package api

import (
	"net/http"
	"testing"
)

// Порог «давно нет копии» (v1.49): меняется из интерфейса, значения по
// умолчанию и границы проверяются.
func TestRPOThreshold(t *testing.T) {
	env := newEnv(t, true)

	rec := env.do(t, http.MethodGet, "/api/v1/settings/rpo", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("состояние: код %d", rec.Code)
	}

	// 6 часов — допустимо и применяется.
	rec = env.do(t, http.MethodPut, "/api/v1/settings/rpo", operatorToken, map[string]any{"hours": 6})
	if rec.Code != http.StatusOK {
		t.Fatalf("запись: код %d: %s", rec.Code, rec.Body)
	}

	// Отрицательное и заведомо чрезмерное — отказ, а не тихая запись.
	for _, bad := range []int{-1, 100000} {
		rec = env.do(t, http.MethodPut, "/api/v1/settings/rpo", operatorToken, map[string]any{"hours": bad})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%d ч: код %d, ожидался 400", bad, rec.Code)
		}
	}

	// 0 — вернуться к значению по умолчанию.
	rec = env.do(t, http.MethodPut, "/api/v1/settings/rpo", operatorToken, map[string]any{"hours": 0})
	if rec.Code != http.StatusOK {
		t.Fatalf("0 ч: код %d", rec.Code)
	}
}
