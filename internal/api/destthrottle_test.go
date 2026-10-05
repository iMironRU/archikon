package api

import (
	"net/http"
	"testing"
)

func destinationThrottle(t *testing.T, env *testEnv, id string) float64 {
	t.Helper()
	for _, d := range decode[[]map[string]any](t, env.do(t, http.MethodGet, "/api/v1/destinations", operatorToken, nil)) {
		if d["id"] == id {
			return d["throttle_bps"].(float64)
		}
	}
	t.Fatalf("назначение %s не найдено в списке", id)
	return 0
}

// Ограничение скорости — свойство назначения: задаётся при создании,
// меняется и снимается отдельно, лежит в журнале намерений (переживает DR).
func TestDestinationThrottle(t *testing.T) {
	env := newEnv(t, true)

	rec := env.do(t, http.MethodPost, "/api/v1/destinations", operatorToken, map[string]any{
		"name": "Папка", "plugin_type": "local",
		"endpoint":     map[string]string{"path": t.TempDir()},
		"throttle_bps": 50_000_000,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("создание: код %d: %s", rec.Code, rec.Body)
	}
	id := decode[map[string]string](t, rec)["id"]
	if got := destinationThrottle(t, env, id); got != 50_000_000 {
		t.Fatalf("ограничение после создания %v", got)
	}

	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/throttle", operatorToken,
		map[string]any{"throttle_bps": 10_000_000}); rec.Code != http.StatusOK {
		t.Fatalf("изменение: код %d: %s", rec.Code, rec.Body)
	}
	if got := destinationThrottle(t, env, id); got != 10_000_000 {
		t.Fatalf("ограничение после изменения %v", got)
	}
	var journaled int
	_ = env.db.QueryRow(`SELECT COUNT(*) FROM S_IntentJournal
		WHERE entity_type = 'Destination' AND entity_id = ? AND payload LIKE '%10000000%'`, id).Scan(&journaled)
	if journaled != 1 {
		t.Fatal("ограничение не записано в журнал намерений — после DR оно пропадёт")
	}

	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/throttle", operatorToken,
		map[string]any{"throttle_bps": 0}); rec.Code != http.StatusOK {
		t.Fatalf("снятие: код %d", rec.Code)
	}
	if got := destinationThrottle(t, env, id); got != 0 {
		t.Fatalf("ограничение не снято: %v", got)
	}
}

// Байты вместо бит или «10» вместо «10 Мбит/с» — сказать сразу, а не
// ждать, пока копия не доедет никогда.
func TestDestinationThrottleRejectsNonsense(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPost, "/api/v1/destinations", operatorToken, map[string]any{
		"name": "Папка", "plugin_type": "local", "endpoint": map[string]string{"path": t.TempDir()},
	})
	id := decode[map[string]string](t, rec)["id"]

	for _, bps := range []int64{-1, 10, 63_999} {
		if rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/throttle", operatorToken,
			map[string]any{"throttle_bps": bps}); rec.Code != http.StatusBadRequest {
			t.Fatalf("ограничение %d принято: код %d", bps, rec.Code)
		}
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/нет/throttle", operatorToken,
		map[string]any{"throttle_bps": 1_000_000}); rec.Code != http.StatusNotFound {
		t.Fatalf("несуществующее назначение: код %d", rec.Code)
	}
}

// Расписание скорости: задаётся вместе с обычным ограничением, лежит в
// журнале намерений, список показывает действующий сейчас лимит; запрос без
// расписания его снимает.
func TestDestinationThrottleSchedule(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPost, "/api/v1/destinations", operatorToken, map[string]any{
		"name": "Папка", "plugin_type": "local", "endpoint": map[string]string{"path": t.TempDir()},
	})
	id := decode[map[string]string](t, rec)["id"]

	// Окно на все сутки — чтобы «сейчас» было предсказуемым в любое время прогона.
	rec = env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/throttle", operatorToken, map[string]any{
		"throttle_bps": 50_000_000,
		"schedule": map[string]any{"timezone": "Asia/Yekaterinburg", "windows": []map[string]any{
			{"from": "00:00", "to": "24:00", "bps": 5_000_000},
		}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}

	var dest map[string]any
	for _, d := range decode[[]map[string]any](t, env.do(t, http.MethodGet, "/api/v1/destinations", operatorToken, nil)) {
		if d["id"] == id {
			dest = d
		}
	}
	if dest["throttle_now_bps"].(float64) != 5_000_000 {
		t.Fatalf("сейчас действует %v, ожидалось окно 5 Мбит/с", dest["throttle_now_bps"])
	}
	if dest["throttle_schedule"] == nil {
		t.Fatal("расписание не вернулось в списке")
	}
	var journaled int
	_ = env.db.QueryRow(`SELECT COUNT(*) FROM S_IntentJournal
		WHERE entity_type = 'Destination' AND entity_id = ? AND payload LIKE '%"windows"%'`, id).Scan(&journaled)
	if journaled != 1 {
		t.Fatal("расписание не записано в журнал намерений")
	}

	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/throttle", operatorToken, map[string]any{
		"throttle_bps": 50_000_000,
		"schedule":     map[string]any{"windows": []map[string]any{{"from": "мусор", "to": "09:00", "bps": 5_000_000}}},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("испорченное расписание принято: код %d", rec.Code)
	}

	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/throttle", operatorToken,
		map[string]any{"throttle_bps": 50_000_000}); rec.Code != http.StatusOK {
		t.Fatalf("снятие расписания: код %d", rec.Code)
	}
	for _, d := range decode[[]map[string]any](t, env.do(t, http.MethodGet, "/api/v1/destinations", operatorToken, nil)) {
		if d["id"] == id && (d["throttle_schedule"] != nil || d["throttle_now_bps"].(float64) != 50_000_000) {
			t.Fatalf("расписание не снято: %v", d)
		}
	}
}
