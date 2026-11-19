package api

import (
	"net/http"
	"testing"
)

// Массовое подтверждение: одна причина даёт десятки алертов, и подтверждать
// их по одному — работа, которую делают формально, не читая.
func TestAlertsBulkAck(t *testing.T) {
	env := newEnv(t, true)
	for _, id := range []string{"al-1", "al-2", "al-3"} {
		mustExecAPI(t, env, `INSERT INTO D_Alerts (id, alert_class, alert_type, severity, payload_json)
		                      VALUES ('`+id+`', 'OPERATIONAL', 'SOURCE_NOT_READY', 'HIGH', '{}')`)
	}

	rec := env.do(t, http.MethodPost, "/api/v1/alerts/ack", operatorToken,
		map[string]any{"ids": []string{"al-1", "al-2"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	if got := decode[map[string]any](t, rec); got["acked"] != float64(2) {
		t.Fatalf("подтверждено %v, ожидалось 2", got["acked"])
	}

	// Повторное подтверждение ничего не меняет и не считается.
	rec = env.do(t, http.MethodPost, "/api/v1/alerts/ack", operatorToken,
		map[string]any{"ids": []string{"al-1"}})
	if got := decode[map[string]any](t, rec); got["acked"] != float64(0) {
		t.Fatalf("повтор: подтверждено %v, ожидалось 0", got["acked"])
	}

	// Неизвестный идентификатор пропускается, а не роняет весь запрос.
	rec = env.do(t, http.MethodPost, "/api/v1/alerts/ack", operatorToken,
		map[string]any{"ids": []string{"al-3", "нет-такого"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("неизвестный id: код %d: %s", rec.Code, rec.Body)
	}
	if got := decode[map[string]any](t, rec); got["acked"] != float64(1) {
		t.Fatalf("неизвестный id: подтверждено %v, ожидалось 1", got["acked"])
	}

	// Пустой список — ошибка запроса, а не «подтвердить всё».
	rec = env.do(t, http.MethodPost, "/api/v1/alerts/ack", operatorToken, map[string]any{"ids": []string{}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("пустой список: код %d, ожидался 400", rec.Code)
	}

	// Viewers только читают — это проверяется общим правилом ролей.
	rec = env.do(t, http.MethodPost, "/api/v1/alerts/ack", viewerToken, map[string]any{"ids": []string{"al-1"}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer: код %d, ожидался 403", rec.Code)
	}
}
