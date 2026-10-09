package max

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/archikon/archikon/pkg/sdk"
)

const testToken = "f9LHodD0cOKGBz-SECRET-xyz"

var testCreds = []byte(`{"token":"` + testToken + `"}`)

// fakeMAX — Bot API MAX: POST /messages. Запоминает последний запрос и
// отвечает заданным статусом и телом.
type fakeMAX struct {
	srv *httptest.Server

	mu     sync.Mutex
	method string
	path   string
	query  url.Values
	auth   string
	ctype  string
	body   newMessageBody
	raw    string
	calls  int

	status  int    // 0 — 200 с объектом message
	reply   string // тело ответа при status != 0
	headers map[string]string
	block   chan struct{} // не nil — ответ ждёт закрытия канала
}

func newFakeMAX(t *testing.T) *fakeMAX {
	t.Helper()
	f := &fakeMAX{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		f.mu.Lock()
		if f.block != nil {
			select {
			case <-f.block:
			default:
				close(f.block)
			}
		}
		f.mu.Unlock()
		f.srv.Close()
	})
	return f
}

func (f *fakeMAX) serve(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls++
	f.method, f.path, f.query = r.Method, r.URL.Path, r.URL.Query()
	f.auth, f.ctype = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
	f.raw = string(b)
	f.body = newMessageBody{}
	_ = json.Unmarshal(b, &f.body)
	status, reply, headers, block := f.status, f.reply, f.headers, f.block
	f.mu.Unlock()

	if block != nil {
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
	}
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/json")
	if status == 0 {
		_, _ = io.WriteString(w, `{"message":{"recipient":{"chat_id":-100},"body":{"mid":"mid.1","text":"ok"}}}`)
		return
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, reply)
}

func newPlugin(t *testing.T, f *fakeMAX, cfg string) *Plugin {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(cfg), &m); err != nil {
		t.Fatal(err)
	}
	m["api_url"] = f.srv.URL
	raw, _ := json.Marshal(m)
	p, err := New(raw)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func testMsg() sdk.Message {
	return sdk.Message{
		ID:        "a1",
		Class:     sdk.ClassOperational,
		Severity:  sdk.SeverityHigh,
		Subject:   "Копия не снялась",
		BodyPlain: "Ошибка: x < y & z > 0",
		Payload: map[string]string{
			sdk.PayloadSeverity: "важно",
			sdk.PayloadSource:   "Бухгалтерия",
			sdk.PayloadClass:    "операционный",
			sdk.PayloadInstance: "SRV-1C",
		},
	}
}

func noToken(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("ожидалась ошибка")
	}
	if strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("токен в тексте ошибки: %v", err)
	}
}

func TestNewValidation(t *testing.T) {
	cases := []struct {
		name, raw, want string
	}{
		{"оба id", `{"chat_id":-1,"user_id":2}`, "что-то одно"},
		{"ни одного", `{}`, "ни chat_id, ни user_id"},
		{"пусто", ``, "ни chat_id, ни user_id"},
		{"нулевой чат", `{"chat_id":0}`, "нулём"},
		{"нулевой пользователь", `{"user_id":0}`, "положительным"},
		{"chat_id строкой", `{"chat_id":"abc"}`, "разобрать"},
		{"схема", `{"chat_id":1,"api_url":"ftp://x.ru"}`, "схема"},
		{"без хоста", `{"chat_id":1,"api_url":"platform-api2.max.ru"}`, "не адрес"},
		{"токен в query", `{"chat_id":1,"api_url":"https://x.ru/?access_token=abc"}`, "без параметров"},
		{"учётные данные", `{"chat_id":1,"api_url":"https://u:p@x.ru"}`, "учётные данные"},
		{"мусор", `{"chat_id":1,"api_url":"::"}`, "не адрес"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := New(json.RawMessage(c.raw))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("New(%s) = %v, ждали ошибку с %q", c.raw, err, c.want)
			}
		})
	}

	p, err := New(json.RawMessage(`{"user_id":42}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.api.String() != defaultAPIURL {
		t.Fatalf("адрес по умолчанию %s", p.api)
	}
	if _, err := New(json.RawMessage(`{"chat_id":-73,"api_url":"http://proxy.local/max/"}`)); err != nil {
		t.Fatalf("прокси с префиксом пути: %v", err)
	}
}

func TestManifest(t *testing.T) {
	p, err := New(json.RawMessage(`{"chat_id":-1}`))
	if err != nil {
		t.Fatal(err)
	}
	m := p.Manifest()
	if m.PluginType != sdk.NotifierMAX || !m.RichFormat || !m.RateLimited || m.Attachments || m.DeliveryReceipt {
		t.Fatalf("манифест %+v", m)
	}
}

func TestSendChat(t *testing.T) {
	f := newFakeMAX(t)
	p := newPlugin(t, f, `{"chat_id":-1234567890}`)
	if err := p.Send(context.Background(), testMsg(), testCreds); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if f.method != http.MethodPost || f.path != "/messages" {
		t.Fatalf("запрос %s %s", f.method, f.path)
	}
	if f.query.Get("chat_id") != "-1234567890" || f.query.Has("user_id") {
		t.Fatalf("query %v", f.query)
	}
	if f.query.Get("disable_link_preview") != "true" {
		t.Fatalf("превью ссылок не выключено: %v", f.query)
	}
	if f.query.Has("access_token") || strings.Contains(f.query.Encode(), "SECRET") {
		t.Fatalf("токен в query: %v", f.query)
	}
	if f.auth != testToken {
		t.Fatalf("Authorization %q", f.auth)
	}
	if !strings.HasPrefix(f.ctype, "application/json") {
		t.Fatalf("Content-Type %q", f.ctype)
	}
	if f.body.Format != "html" {
		t.Fatalf("format %q", f.body.Format)
	}
	want := "<b>❗ Копия не снялась</b>\n\nОшибка: x &lt; y &amp; z &gt; 0\n\n<i>Бухгалтерия · операционный · SRV-1C</i>"
	if f.body.Text != want {
		t.Fatalf("текст\n%q\nждали\n%q", f.body.Text, want)
	}
	var keys map[string]any
	_ = json.Unmarshal([]byte(f.raw), &keys)
	if len(keys) != 2 {
		t.Fatalf("лишние поля в теле: %s", f.raw)
	}
}

func TestSendUser(t *testing.T) {
	f := newFakeMAX(t)
	p := newPlugin(t, f, `{"user_id":987}`)
	msg := testMsg()
	msg.Payload[sdk.PayloadSeverity] = "к сведению"
	msg.Payload[sdk.PayloadSource] = "<script>"
	if err := p.Send(context.Background(), msg, testCreds); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if f.query.Get("user_id") != "987" || f.query.Has("chat_id") {
		t.Fatalf("query %v", f.query)
	}
	if !strings.HasPrefix(f.body.Text, "<b>ℹ️ Копия") || !strings.Contains(f.body.Text, "<i>&lt;script&gt; · ") {
		t.Fatalf("текст %q", f.body.Text)
	}
}

func TestRenderSeverityAndFallbacks(t *testing.T) {
	msg := sdk.Message{Severity: sdk.SeverityMedium, Payload: map[string]string{sdk.PayloadTitle: "Тест"}}
	got, err := render(msg)
	if err != nil {
		t.Fatal(err)
	}
	if got != "<b>⚠️ Тест</b>" {
		t.Fatalf("render %q", got)
	}
	if _, err := render(sdk.Message{}); err == nil {
		t.Fatal("пустое сообщение прошло")
	}
}

func TestSendTruncates(t *testing.T) {
	f := newFakeMAX(t)
	p := newPlugin(t, f, `{"chat_id":-1}`)
	msg := testMsg()
	// Тело из спецсимволов: экранированное оно в 4–5 раз длиннее.
	msg.BodyPlain = strings.Repeat("я<&>", 3000)
	msg.Subject = strings.Repeat("З", 5000)
	if err := p.Send(context.Background(), msg, testCreds); err != nil {
		t.Fatalf("Send: %v", err)
	}
	txt := f.body.Text
	if n := utf8.RuneCountInString(txt); n > maxText {
		t.Fatalf("текст %d рун > %d", n, maxText)
	}
	if !strings.HasSuffix(txt, "</i>") || !strings.Contains(txt, "…</b>") || !strings.Contains(txt, "…\n\n<i>") {
		t.Fatalf("обрезка порвала разметку: …%q", txt[len(txt)-200:])
	}
	// Ни одной разорванной сущности: после удаления целых сущностей «&» нет.
	body := txt[strings.Index(txt, "</b>")+len("</b>"):]
	clean := strings.NewReplacer("&amp;", "", "&lt;", "", "&gt;", "").Replace(body)
	if strings.Contains(clean, "&") {
		t.Fatal("разорванная HTML-сущность")
	}
	if !utf8.ValidString(txt) {
		t.Fatal("разорвана руна")
	}

	// Короткое сообщение не трогается, а лимит набирается почти до упора.
	if got := cutEscaped(strings.Repeat("&", 10), 25); got != strings.Repeat("&amp;", 4)+"…" {
		t.Fatalf("cutEscaped %q", got)
	}
}

func TestSendErrors(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		reply   string
		headers map[string]string
		want    []string
	}{
		{"401", 401, `{"code":"verify.token","message":"Invalid access_token: ` + testToken + `"}`, nil,
			[]string{"токен бота не принят", "401", "verify.token"}},
		{"403", 403, `{"code":"chat.denied","message":"Bot is not a member"}`, nil,
			[]string{"токен бота не принят или бот не допущен", "chat.denied"}},
		{"404", 404, `{"code":"not.found","message":"Chat -1 not found"}`, nil,
			[]string{"чат или пользователь не найден", "Chat -1 not found"}},
		{"400 not.found", 400, `{"code":"chat.not.found","message":"chat not found"}`, nil,
			[]string{"не найден", "chat.not.found"}},
		{"429", 429, `{"code":"too.many.requests","message":"Too many requests"}`, nil,
			[]string{"частоту", "повторить позже"}},
		{"429 Retry-After", 429, `{}`, map[string]string{"Retry-After": "7"},
			[]string{"повторить через 7 с"}},
		{"500 не JSON", 500, `<html>oops ` + testToken + `</html>`, nil,
			[]string{"MAX ответил 500", "Internal Server Error"}},
		{"503", 503, `{"code":"service.unavailable","message":"later"}`, nil,
			[]string{"временно недоступен"}},
		{"200 не ответ API", 200, `<html>proxy</html>`, nil,
			[]string{"не похож на ответ"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeMAX(t)
			f.status, f.reply, f.headers = c.status, c.reply, c.headers
			p := newPlugin(t, f, `{"chat_id":-1}`)
			err := p.Send(context.Background(), testMsg(), testCreds)
			noToken(t, err)
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("ошибка %q без %q", err, w)
				}
			}
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status != c.status {
				t.Fatalf("нет *APIError со статусом %d: %v", c.status, err)
			}
		})
	}
}

func TestSendNetworkError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // порт свободен — соединение будет отвергнуто
	p, err := New(json.RawMessage(`{"chat_id":-1,"api_url":"http://` + addr + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	err = p.Send(context.Background(), testMsg(), testCreds)
	noToken(t, err)
	if strings.Contains(err.Error(), "/messages") || strings.Contains(err.Error(), "chat_id") {
		t.Fatalf("адрес запроса в ошибке: %v", err)
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		t.Fatalf("*url.Error не снят: %v", err)
	}
}

func TestSendContextCancel(t *testing.T) {
	f := newFakeMAX(t)
	f.block = make(chan struct{})
	p := newPlugin(t, f, `{"chat_id":-1}`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	err := p.Send(ctx, testMsg(), testCreds)
	noToken(t, err)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ждали context.Canceled: %v", err)
	}
	if strings.Contains(err.Error(), f.srv.URL) {
		t.Fatalf("адрес в ошибке: %v", err)
	}
}

func TestCreds(t *testing.T) {
	f := newFakeMAX(t)
	p := newPlugin(t, f, `{"chat_id":-1}`)
	for _, c := range [][]byte{nil, []byte("  "), []byte(`{}`), []byte(`{"token":"  "}`)} {
		if err := p.Send(context.Background(), testMsg(), c); !errors.Is(err, ErrNoCreds) {
			t.Fatalf("креды %q: %v", c, err)
		}
	}
	err := p.Send(context.Background(), testMsg(), []byte(`{"token":"abc def`+testToken+`"}`))
	if !errors.Is(err, ErrBadToken) {
		t.Fatalf("токен с пробелом: %v", err)
	}
	noToken(t, err)
	err = p.Send(context.Background(), testMsg(), []byte(`not json `+testToken))
	noToken(t, err)
	if f.calls != 0 {
		t.Fatalf("с негодными кредами ушёл запрос (%d)", f.calls)
	}
}
