package webhook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/archikon/archikon/pkg/sdk"
)

func msg() sdk.Message {
	return sdk.Message{
		ID:        "al-1",
		Class:     "операционный",
		Severity:  sdk.SeverityHigh,
		Subject:   "Копия не снялась: buh_004",
		BodyPlain: "Источник buh_004: нет соединения с СУБД",
		Payload: map[string]string{
			sdk.PayloadType:     "BACKUP_FAILED",
			sdk.PayloadSeverity: "важно",
			sdk.PayloadSource:   "buh_004",
			sdk.PayloadAt:       "2026-11-18T06:26:28Z",
		},
	}
}

// Алерт уходит POST-ом с плоскими фактами и payload ядра: приёмник в закрытом
// контуре (Kuma, Zabbix, свой скрипт) не должен разбирать текст сообщения.
func TestSendPostsAlert(t *testing.T) {
	var got envelope
	var contentType, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("метод %s, ожидался POST", r.Method)
		}
		contentType = r.Header.Get("Content-Type")
		auth = r.Header.Get("X-Auth-Token")
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("тело не JSON: %v (%s)", err, body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	raw, _ := json.Marshal(map[string]string{"url": srv.URL + "/hook", "token_header": "X-Auth-Token"})
	p, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Send(context.Background(), msg(), []byte("s3cret")); err != nil {
		t.Fatalf("отправка: %v", err)
	}
	if !strings.HasPrefix(contentType, "application/json") {
		t.Fatalf("Content-Type %q", contentType)
	}
	if auth != "s3cret" {
		t.Fatalf("токен в заголовке %q", auth)
	}
	if got.Type != "BACKUP_FAILED" || got.Severity != "важно" || got.Body == "" {
		t.Fatalf("факты не разложены: %+v", got)
	}
	if got.At != "2026-11-18T06:26:28Z" {
		t.Fatalf("время %q", got.At)
	}
	if got.Payload[sdk.PayloadSource] != "buh_004" {
		t.Fatalf("payload потерян: %+v", got.Payload)
	}
}

// Ошибка приёмника видна, но токен в неё не попадает — иначе секрет канала
// уедет в журнал инстанса и в следующий алерт.
func TestSendErrorHidesToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"bad token s3cret"}`)
	}))
	defer srv.Close()

	raw, _ := json.Marshal(map[string]string{"url": srv.URL, "token_header": "Authorization", "token_prefix": "Bearer"})
	p, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	err = p.Send(context.Background(), msg(), []byte("s3cret"))
	if err == nil {
		t.Fatal("ожидалась ошибка")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("токен в тексте ошибки: %v", err)
	}
	if !strings.Contains(err.Error(), "401") {
		t.Fatalf("нет кода ответа: %v", err)
	}
}

// Описание проверяется до сети: пустой адрес, чужой протокол, токен без
// заголовка — ошибка при создании канала, а не в три часа ночи при алерте.
func TestNewValidatesConfig(t *testing.T) {
	cases := []struct{ name, raw string }{
		{"пустой адрес", `{}`},
		{"не адрес", `{"url":"не-адрес"}`},
		{"чужая схема", `{"url":"ftp://h/p"}`},
		{"учётные данные в адресе", `{"url":"http://u:p@h/p"}`},
		{"плохое имя заголовка", `{"url":"http://h/p","token_header":"Плохой Заголовок"}`},
		{"отрицательный таймаут", `{"url":"http://h/p","timeout_s":-1}`},
	}
	for _, c := range cases {
		if _, err := New(json.RawMessage(c.raw)); err == nil {
			t.Fatalf("%s: ожидалась ошибка", c.name)
		}
	}
	// Секрет есть, а класть его некуда — это ошибка отправки, не создания:
	// канал без токена (например, приёмник в доверенной сети) законен.
	raw, _ := json.Marshal(map[string]string{"url": "http://127.0.0.1:9/push"})
	p, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Send(context.Background(), msg(), []byte("лишний-секрет")); err == nil {
		t.Fatal("секрет без token_header должен отвергаться")
	}
}
