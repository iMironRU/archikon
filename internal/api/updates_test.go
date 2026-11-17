package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/archikon/archikon/internal/updates"
)

// Канал обновлений: служба отдаёт сведения и запоминает адрес настройкой,
// но ничего не скачивает и не ставит (docs/distribution.md §3).
func TestUpdatesSettingsAndState(t *testing.T) {
	env := newEnv(t, true)
	env.server.Updates = updates.NewChecker(updates.Config{Current: "0.2.0"})

	rec := env.do(t, http.MethodGet, "/api/v1/updates", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	var st updates.State
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Mode != updates.ModeOff || st.Current != "0.2.0" {
		t.Fatalf("без адреса канал должен быть выключен: %+v", st)
	}

	rec = env.do(t, http.MethodPut, "/api/v1/settings/updates", operatorToken,
		map[string]string{"url": "https://dl.example/archikon/latest.json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("запись адреса: код %d: %s", rec.Code, rec.Body)
	}
	if got := env.server.Updates.State(); got.Mode != updates.ModeNotify || got.URL == "" {
		t.Fatalf("проверялка не узнала адрес: %+v", got)
	}
	// Настройка — намерение: переживает перезапуск и попадает в экспорт.
	var journaled int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM S_IntentJournal
		WHERE entity_type = 'InstanceSetting' AND entity_id = 'updates'`).Scan(&journaled); err != nil {
		t.Fatal(err)
	}
	if journaled == 0 {
		t.Fatal("настройка канала не записана в журнал намерений")
	}

	// Пустой адрес — выключить проверку (требование закрытых контуров).
	if rec := env.do(t, http.MethodPut, "/api/v1/settings/updates", operatorToken,
		map[string]string{"url": "  "}); rec.Code != http.StatusOK {
		t.Fatalf("выключение канала: код %d", rec.Code)
	}
	if got := env.server.Updates.State(); got.Mode != updates.ModeOff {
		t.Fatalf("канал не выключился: %+v", got)
	}

	for _, tc := range []struct {
		token string
		url   string
		code  int
	}{
		{operatorToken, "ftp://dl.example/latest.json", http.StatusBadRequest},
		{viewerToken, "https://dl.example/latest.json", http.StatusForbidden},
	} {
		if rec := env.do(t, http.MethodPut, "/api/v1/settings/updates", tc.token,
			map[string]string{"url": tc.url}); rec.Code != tc.code {
			t.Fatalf("%s: код %d, ожидался %d", tc.url, rec.Code, tc.code)
		}
	}
}
