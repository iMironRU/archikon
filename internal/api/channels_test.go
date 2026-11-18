package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const testBotToken = "123456:ABCdefGHIjklMNOpqrSTUvwxYZ012345"

// fakeTelegram — Bot API в процессе: запоминает тексты сообщений.
func fakeTelegram(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+testBotToken+"/sendMessage" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
			return
		}
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		texts = append(texts, body.Text)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), texts...) }
}

// Каналы уведомлений (v1.26): проба без сохранения, создание с секретом
// мимо журнала, проверочное сообщение, правка, удаление вместе с секретом.
func TestChannelsLifecycle(t *testing.T) {
	env := newEnv(t, true)
	srv, texts := fakeTelegram(t)
	config := map[string]any{"chat_id": "-100123", "api_url": srv.URL}
	creds := map[string]string{"token": testBotToken}
	journal := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`)

	// Проба: сообщение ушло, ничего не сохранено.
	rec := env.do(t, http.MethodPost, "/api/v1/channels/probe", operatorToken,
		map[string]any{"plugin_type": "telegram", "config": config, "credentials": creds})
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != http.StatusOK || !res.OK || len(texts()) != 1 || !strings.Contains(texts()[0], "Проверка канала") {
		t.Fatalf("проба: код %d, %+v, сообщения %q", rec.Code, res, texts())
	}
	// Проба с чужим токеном — отказ без токена в тексте.
	rec = env.do(t, http.MethodPost, "/api/v1/channels/probe", operatorToken,
		map[string]any{"plugin_type": "telegram", "config": config, "credentials": map[string]string{"token": "999:zzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"}})
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.OK || strings.Contains(rec.Body.String(), "zzzzzzzz") {
		t.Fatalf("проба с чужим токеном: %s", rec.Body)
	}
	if after := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`); after != journal {
		t.Fatal("проба попала в журнал")
	}

	// Кривое описание и подписка — 400.
	for name, body := range map[string]map[string]any{
		"без имени":       {"name": " ", "plugin_type": "telegram", "config": config, "subscribed_classes": []string{"OPERATIONAL"}},
		"неизвестный вид": {"name": "Х", "plugin_type": "pigeon", "config": config},
		"без чата":        {"name": "Х", "plugin_type": "telegram", "config": map[string]any{}},
		"чужой класс":     {"name": "Х", "plugin_type": "telegram", "config": config, "subscribed_classes": []string{"ALL"}},
		"секрет в описании": {"name": "Х", "plugin_type": "telegram",
			"config": map[string]any{"chat_id": "1", "token": testBotToken}},
	} {
		if rec := env.do(t, http.MethodPost, "/api/v1/channels", operatorToken, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: код %d, ожидался 400: %s", name, rec.Code, rec.Body)
		}
	}

	rec = env.do(t, http.MethodPost, "/api/v1/channels", operatorToken, map[string]any{
		"name": "Дежурный", "plugin_type": "telegram", "config": config, "credentials": creds,
		"subscribed_classes": []string{"OPERATIONAL", "OPERATIONAL"}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("создать: код %d: %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if n := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal WHERE payload LIKE ?`, "%"+testBotToken+"%"); n != 0 {
		t.Fatal("токен бота попал в журнал намерений")
	}

	list := func() (out struct {
		Channels []channelView `json:"channels"`
		Covered  bool          `json:"governance_covered"`
	}) {
		t.Helper()
		rec := env.do(t, http.MethodGet, "/api/v1/channels", viewerToken, nil)
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%v: %s", err, rec.Body)
		}
		return out
	}
	l := list()
	if len(l.Channels) != 1 || !l.Channels[0].HasSecret || !l.Channels[0].Enabled || l.Covered ||
		len(l.Channels[0].SubscribedClasses) != 1 || strings.Contains(string(l.Channels[0].Config), testBotToken) {
		t.Fatalf("список: %+v", l)
	}

	if rec := env.do(t, http.MethodPost, "/api/v1/channels/"+created.ID+"/test", operatorToken, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("проверка канала: код %d: %s", rec.Code, rec.Body)
	}

	// Подписка на governance — экран перестаёт предупреждать.
	if rec := env.do(t, http.MethodPut, "/api/v1/channels/"+created.ID, operatorToken, map[string]any{
		"name": "ИБ", "config": config, "subscribed_classes": []string{"GOVERNANCE"}}); rec.Code != http.StatusOK {
		t.Fatalf("правка: код %d: %s", rec.Code, rec.Body)
	}
	if l := list(); !l.Covered || l.Channels[0].Name != "ИБ" || l.Channels[0].PluginType != "telegram" {
		t.Fatalf("после правки: %+v", l)
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/channels/"+created.ID, viewerToken, map[string]any{"name": "Х"}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer правит: код %d", rec.Code)
	}

	if rec := env.do(t, http.MethodDelete, "/api/v1/channels/"+created.ID, operatorToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("удалить: код %d: %s", rec.Code, rec.Body)
	}
	if n := countRows(t, env, `SELECT COUNT(*) FROM S_Secrets WHERE owner_ref = ?`, created.ID); n != 0 {
		t.Fatal("секрет канала остался")
	}
	if l := list(); len(l.Channels) != 0 {
		t.Fatalf("после удаления: %+v", l)
	}
}

// Список каналов должен открываться и после первой доставки: ядро пишет
// sent_at через CURRENT_TIMESTAMP, то есть ТЕКСТОМ, и колонка не читается как
// sql.NullTime. Баг был живым: ровно в момент, когда алерт дошёл, экран
// «Уведомления» начинал отвечать 500.
func TestChannelsListAfterDelivery(t *testing.T) {
	env := newEnv(t, true)
	srv, _ := fakeTelegram(t)
	config := map[string]any{"chat_id": "-100123", "api_url": srv.URL}

	rec := env.do(t, http.MethodPost, "/api/v1/channels", operatorToken, map[string]any{
		"name": "почта дежурного", "plugin_type": "telegram",
		"subscribed_classes": []string{"OPERATIONAL"}, "config": config,
		"credentials": map[string]string{"token": testBotToken},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("создание: код %d: %s", rec.Code, rec.Body)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	if _, err := env.db.Exec(`INSERT INTO D_Alerts (id, alert_class, alert_type, severity, payload_json)
		VALUES ('al-1', 'OPERATIONAL', 'BACKUP_FAILED', 'HIGH', '{}')`); err != nil {
		t.Fatalf("подготовка алерта: %v", err)
	}
	if _, err := env.db.Exec(`INSERT INTO S_AlertDeliveries (alert_ref, channel_ref, status, sent_at, attempts)
		VALUES ('al-1', ?, 'SENT', CURRENT_TIMESTAMP, 1)`, created.ID); err != nil {
		t.Fatalf("подготовка доставки: %v", err)
	}

	rec = env.do(t, http.MethodGet, "/api/v1/channels", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("список после доставки: код %d: %s", rec.Code, rec.Body)
	}
	var list struct {
		Channels []struct {
			Delivery struct {
				Sent24h    int     `json:"sent_24h"`
				LastSentAt *string `json:"last_sent_at"`
			} `json:"delivery"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Channels) != 1 || list.Channels[0].Delivery.Sent24h != 1 {
		t.Fatalf("доставка не учтена: %s", rec.Body)
	}
	if list.Channels[0].Delivery.LastSentAt == nil {
		t.Fatalf("время последней доставки потеряно: %s", rec.Body)
	}
}
