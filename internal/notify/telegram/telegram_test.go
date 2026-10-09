package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

const (
	testToken  = "123456789:AAH-секрет_неверный" // не по формату — для проверки формата
	goodToken  = "123456789:AAHsecretPartOfTheToken_x-1234"
	goodSecret = "AAHsecretPartOfTheToken_x-1234"
)

func creds(tok string) []byte {
	b, _ := json.Marshal(Credentials{Token: tok})
	return b
}

// fakeBot — Bot API: запоминает запросы, отвечает заданным.
type fakeBot struct {
	srv *httptest.Server

	mu     sync.Mutex
	paths  []string
	bodies []map[string]any
	raw    []string

	status int    // 0 — 200
	reply  string // тело ответа; пусто — {"ok":true,...}
	delay  time.Duration
}

func newFakeBot(t *testing.T) *fakeBot {
	t.Helper()
	f := &fakeBot{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeBot) serve(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	f.mu.Lock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	f.bodies = append(f.bodies, m)
	f.raw = append(f.raw, string(b))
	status, reply, delay := f.status, f.reply, f.delay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if status == 0 {
		status = http.StatusOK
	}
	if reply == "" {
		reply = `{"ok":true,"result":{"message_id":1}}`
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, reply)
}

func newPlugin(t *testing.T, cfg string) *Plugin {
	t.Helper()
	p, err := New(json.RawMessage(cfg))
	if err != nil {
		t.Fatalf("New(%s): %v", cfg, err)
	}
	return p
}

func testMsg() sdk.Message {
	return sdk.Message{
		ID: "1", Class: sdk.ClassOperational, Severity: sdk.SeverityHigh,
		Subject:   "Копия не снялась",
		BodyPlain: "База <Бух> & ЗУП: ошибка",
		Payload: map[string]string{
			sdk.PayloadType: "BACKUP_FAILED", sdk.PayloadSeverity: "важно",
			sdk.PayloadClass: "операционный", sdk.PayloadSource: "Бух<3>",
			sdk.PayloadInstance: "SRV-1",
		},
	}
}

// noSecret — в тексте ошибки нет ни токена, ни его секретной части.
func noSecret(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("ожидалась ошибка")
	}
	s := err.Error()
	if strings.Contains(s, goodToken) || strings.Contains(s, goodSecret) || strings.Contains(s, "/bot") {
		t.Fatalf("токен или адрес в тексте ошибки: %q", s)
	}
}

func TestConfigValidation(t *testing.T) {
	ok := []string{
		`{"chat_id":"123456"}`,
		`{"chat_id":"-1001234567890"}`,
		`{"chat_id":-1001234567890}`,
		`{"chat_id":"@archikon_alerts"}`,
		`{"chat_id":"42","thread_id":7,"silent":true}`,
		`{"chat_id":"42","api_url":"http://127.0.0.1:8081"}`,
		`{"chat_id":"42","api_url":"https://tg-proxy.example.ru/"}`,
	}
	for _, c := range ok {
		if _, err := New(json.RawMessage(c)); err != nil {
			t.Errorf("New(%s): %v", c, err)
		}
	}
	bad := []string{
		``,
		`{}`,
		`{"chat_id":""}`,
		`{"chat_id":"0"}`,
		`{"chat_id":"12a"}`,
		`{"chat_id":"@ab"}`,
		`{"chat_id":"archikon"}`,
		`{"chat_id":true}`,
		`{"chat_id":"42","thread_id":-1}`,
		`{"chat_id":"42","api_url":"api.telegram.org"}`,
		`{"chat_id":"42","api_url":"ftp://api.telegram.org"}`,
		`{"chat_id":"42","api_url":"https://api.telegram.org/bot123:abc"}`,
		`{"chat_id":"42","api_url":"https://api.telegram.org/proxy"}`,
		`{"chat_id":"42","api_url":"https://api.telegram.org?x=1"}`,
		`{"chat_id":"42","api_url":"https://u:p@api.telegram.org"}`,
		`не json`,
	}
	for _, c := range bad {
		if _, err := New(json.RawMessage(c)); err == nil {
			t.Errorf("New(%s) принят, ожидался отказ", c)
		}
	}
	p := newPlugin(t, `{"chat_id":"1"}`)
	if p.api.String() != defaultAPIURL {
		t.Errorf("адрес по умолчанию %q", p.api)
	}
}

func TestManifest(t *testing.T) {
	m := newPlugin(t, `{"chat_id":"1"}`).Manifest()
	if m.PluginType != sdk.NotifierTelegram || !m.RichFormat || !m.RateLimited || m.Attachments {
		t.Fatalf("манифест: %+v", m)
	}
}

func TestCreds(t *testing.T) {
	f := newFakeBot(t)
	p := newPlugin(t, `{"chat_id":"1","api_url":"`+f.srv.URL+`"}`)
	ctx := context.Background()
	if err := p.Send(ctx, testMsg(), nil); !errors.Is(err, ErrNoCreds) {
		t.Errorf("без кредов: %v", err)
	}
	if err := p.Send(ctx, testMsg(), creds("  ")); !errors.Is(err, ErrNoCreds) {
		t.Errorf("пустой токен: %v", err)
	}
	if err := p.Send(ctx, testMsg(), creds(testToken)); !errors.Is(err, ErrBadToken) {
		t.Errorf("токен не по формату: %v", err)
	} else if strings.Contains(err.Error(), "секрет") {
		t.Errorf("токен в ошибке: %v", err)
	}
	if err := p.Send(ctx, testMsg(), []byte(`{"token":"`+goodSecret)); err == nil || strings.Contains(err.Error(), goodSecret) {
		t.Errorf("битый JSON кредов: %v", err)
	}
	if len(f.paths) != 0 {
		t.Errorf("с негодными кредами ушёл запрос: %v", f.paths)
	}
}

func TestSendOK(t *testing.T) {
	f := newFakeBot(t)
	p := newPlugin(t, `{"chat_id":"-1001234567890","thread_id":17,"silent":true,"api_url":"`+f.srv.URL+`/"}`)
	if err := p.Send(context.Background(), testMsg(), creds(goodToken)); err != nil {
		t.Fatal(err)
	}
	if len(f.paths) != 1 || f.paths[0] != "POST /bot"+goodToken+"/sendMessage" {
		t.Fatalf("запросы: %v", f.paths)
	}
	b := f.bodies[0]
	if b["chat_id"] != "-1001234567890" || b["parse_mode"] != "HTML" ||
		b["message_thread_id"] != float64(17) || b["disable_notification"] != true {
		t.Errorf("тело: %s", f.raw[0])
	}
	if lp, _ := b["link_preview_options"].(map[string]any); lp["is_disabled"] != true {
		t.Errorf("превью ссылок не отключено: %s", f.raw[0])
	}
	want := "<b>❗ Копия не снялась</b>\n\nБаза &lt;Бух&gt; &amp; ЗУП: ошибка\n\n<i>Бух&lt;3&gt; · операционный · SRV-1</i>"
	if b["text"] != want {
		t.Errorf("текст:\n%q\nожидался\n%q", b["text"], want)
	}
}

func TestSendMinimal(t *testing.T) {
	f := newFakeBot(t)
	p := newPlugin(t, `{"chat_id":"@archikon_alerts","api_url":"`+f.srv.URL+`"}`)
	msg := sdk.Message{Severity: sdk.SeverityMedium, BodyPlain: "x", Payload: map[string]string{sdk.PayloadTitle: "Тест"}}
	if err := p.Send(context.Background(), msg, creds(goodToken)); err != nil {
		t.Fatal(err)
	}
	b := f.bodies[0]
	if _, ok := b["message_thread_id"]; ok {
		t.Errorf("thread_id без темы: %s", f.raw[0])
	}
	if _, ok := b["disable_notification"]; ok {
		t.Errorf("disable_notification без silent: %s", f.raw[0])
	}
	if b["chat_id"] != "@archikon_alerts" || b["text"] != "<b>⚠️ Тест</b>\n\nx" {
		t.Errorf("тело: %s", f.raw[0])
	}
	if err := p.Send(context.Background(), sdk.Message{}, creds(goodToken)); err == nil {
		t.Error("пустое сообщение отправлено")
	}
}

func TestSeverityEmoji(t *testing.T) {
	cases := map[string]string{"важно": "❗", "внимание": "⚠️", "к сведению": "ℹ️", "": ""}
	for sev, want := range cases {
		got := severityEmoji(sdk.Message{Payload: map[string]string{sdk.PayloadSeverity: sev}})
		if got != want {
			t.Errorf("%q → %q, ожидалось %q", sev, got, want)
		}
	}
	if severityEmoji(sdk.Message{Severity: sdk.SeverityLow}) != "ℹ️" {
		t.Error("запасной вариант по коду важности")
	}
}

var tagRe = regexp.MustCompile(`</?[bi]>`)

// visible — текст, каким его увидит Telegram после разбора разметки.
func visible(s string) string { return html.UnescapeString(tagRe.ReplaceAllString(s, "")) }

func TestLongTextTruncated(t *testing.T) {
	f := newFakeBot(t)
	p := newPlugin(t, `{"chat_id":"1","api_url":"`+f.srv.URL+`"}`)
	msg := testMsg()
	// Экранирование раздувает «<» до «&lt;», эмодзи вне BMP — две единицы UTF-16.
	msg.BodyPlain = strings.Repeat("<&>я😀", 3000)
	if err := p.Send(context.Background(), msg, creds(goodToken)); err != nil {
		t.Fatal(err)
	}
	text := f.bodies[0]["text"].(string)
	v := visible(text)
	if n := len16(v); n > maxText || n < maxText-2 {
		t.Errorf("видимая длина %d единиц UTF-16, ожидалось около %d", n, maxText)
	}
	if !strings.HasPrefix(text, "<b>❗ Копия не снялась</b>\n\n&lt;&amp;&gt;я😀") ||
		!strings.HasSuffix(text, "…\n\n<i>Бух&lt;3&gt; · операционный · SRV-1</i>") {
		t.Errorf("начало/конец: %q … %q", text[:60], text[len(text)-80:])
	}
	// Обрезка не рвёт сущности: после «&» всегда целая сущность.
	if regexp.MustCompile(`&(?:[^lag]|l[^t]|g[^t]|a[^m])`).MatchString(text) {
		t.Error("рваная HTML-сущность")
	}
	if !strings.Contains(text, "…") || strings.ContainsRune(text, '�') {
		t.Error("обрезка не по границе руны")
	}

	// Заголовок-простыня тоже ограничен, и тело не вытесняется целиком.
	msg.Subject = strings.Repeat("З", 10000)
	if err := p.Send(context.Background(), msg, creds(goodToken)); err != nil {
		t.Fatal(err)
	}
	v = visible(f.bodies[1]["text"].(string))
	if n := len16(v); n > maxText {
		t.Errorf("с длинным заголовком видимая длина %d", n)
	}
}

func TestCut(t *testing.T) {
	if cut("abc", 3) != "abc" || cut("abcd", 3) != "ab…" || cut("😀😀", 3) != "😀…" || cut("😀😀", 2) != "…" {
		t.Errorf("cut: %q %q %q", cut("abcd", 3), cut("😀😀", 3), cut("😀😀", 2))
	}
}

func TestAPIErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		reply  string
		want   string
	}{
		{"401", 401, `{"ok":false,"error_code":401,"description":"Unauthorized"}`, "токен бота"},
		{"404", 404, `{"ok":false,"error_code":404,"description":"Not Found"}`, "токен бота"},
		{"chat", 400, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`, "чат не найден: добавьте бота в чат / напишите боту /start"},
		{"thread", 400, `{"ok":false,"error_code":400,"description":"Bad Request: message thread not found"}`, "тема форума"},
		{"429", 429, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 35","parameters":{"retry_after":35}}`, "повторить через 35 с"},
		{"403", 403, `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`, "бот не может писать"},
		{"migrate", 400, `{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-1009876}}`, "-1009876"},
		{"echo", 400, `{"ok":false,"error_code":400,"description":"Bad Request: token ` + goodToken + ` bad"}`, "Telegram ответил 400"},
		{"proxy", 502, `<html>Bad Gateway</html>`, "Telegram ответил 502: Bad Gateway"},
		{"ok-false-200", 200, `{"ok":false}`, "Telegram ответил 200"},
		{"redirect", 302, ``, "Telegram ответил 302"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeBot(t)
			f.status, f.reply = c.status, c.reply
			if c.reply == "" {
				f.reply = " "
			}
			p := newPlugin(t, `{"chat_id":"1","api_url":"`+f.srv.URL+`"}`)
			err := p.Send(context.Background(), testMsg(), creds(goodToken))
			noSecret(t, err)
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("ошибка %q, ожидалось %q", err, c.want)
			}
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status != c.status {
				t.Errorf("нет *APIError со статусом %d: %v", c.status, err)
			}
			if c.status == 429 && ae.RetryAfter != 35 {
				t.Errorf("RetryAfter %d", ae.RetryAfter)
			}
		})
	}
}

func TestNetworkErrorHasNoToken(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // порт закрыт: соединение будет отвергнуто
	p := newPlugin(t, `{"chat_id":"1","api_url":"http://`+addr+`"}`)
	err = p.Send(context.Background(), testMsg(), creds(goodToken))
	noSecret(t, err)
	var oe *net.OpError
	if !errors.As(err, &oe) {
		t.Errorf("причина отказа потеряна: %v", err)
	}
}

func TestContextCancel(t *testing.T) {
	f := newFakeBot(t)
	f.delay = 5 * time.Second
	p := newPlugin(t, `{"chat_id":"1","api_url":"`+f.srv.URL+`"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := p.Send(ctx, testMsg(), creds(goodToken))
	noSecret(t, err)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ожидалась отмена по контексту: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Error("отмена контекста не прервала запрос")
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	err = p.Send(ctx2, testMsg(), creds(goodToken))
	noSecret(t, err)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("ожидалась context.Canceled: %v", err)
	}
}

func TestRedact(t *testing.T) {
	base := errors.New("dial " + goodToken + " и " + goodSecret)
	err := redact(base, goodToken)
	noSecret(t, err)
	if !errors.Is(err, base) {
		t.Error("цепочка ошибки потеряна")
	}
	if redact(context.Canceled, goodToken) != context.Canceled {
		t.Error("ошибку без токена трогать незачем")
	}
}
