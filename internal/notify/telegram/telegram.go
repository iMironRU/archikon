// Package telegram — канал уведомлений «Telegram» поверх Bot API
// (https://core.telegram.org/bots/api#sendmessage).
//
// Основание: archikon.md §9.3, контракт sdk.NotifierPlugin.
//
// Плагин поднимается из описания канала без секретов (чат, тема, адрес API);
// токен бота приходит в каждый Send из S_Secrets. Токен стоит в пути запроса
// (/bot<token>/…), поэтому ни адрес запроса, ни что-либо с токеном в текст
// ошибки не попадает: сетевые ошибки снимаются с *url.Error, а всё, что
// осталось, дополнительно вычищается от токена.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/archikon/archikon/pkg/sdk"
)

const (
	defaultAPIURL = "https://api.telegram.org"

	// maxText — лимит текста sendMessage после разбора разметки. Telegram
	// считает в единицах UTF-16; считаем так же — это строже подсчёта рун.
	maxText = 4096
	// maxSubject и maxFooter — потолки заголовка и подписи: тело получает
	// всё остальное, и заголовок-простыня его не вытеснит.
	maxSubject = 1024
	maxFooter  = 512

	// maxResponse — потолок ответа API: ответ на sendMessage — сотни байт.
	maxResponse = 64 << 10

	timeout = 30 * time.Second
)

// Config — описание канала. Секретов здесь нет: токен бота — в S_Secrets.
type Config struct {
	// ChatID — куда писать: числовой id чата (у групп и каналов отрицательный,
	// -100…) или @username публичного канала. Обязателен. В JSON можно
	// строкой или числом.
	ChatID ChatID `json:"chat_id"`
	// ThreadID — тема форума (message_thread_id); 0 — без темы.
	ThreadID int64 `json:"thread_id,omitempty"`
	// APIURL — адрес Bot API: свой сервер Bot API или прокси, если
	// api.telegram.org недоступен. Только схема и хост, без пути: путь
	// /bot<token>/… плагин строит сам. По умолчанию https://api.telegram.org.
	APIURL string `json:"api_url,omitempty"`
	// Silent — доставлять без звука (disable_notification).
	Silent bool `json:"silent,omitempty"`
	// Proxy — адрес прокси без учётных данных: `socks5://host:1080` или
	// `http://host:3128`. Нужен там, где api.telegram.org недоступен напрямую
	// (в РФ это обычное дело). Логин и пароль — в Credentials, чтобы не
	// попасть в журнал намерений и выгрузку.
	Proxy string `json:"proxy,omitempty"`
}

// ChatID — id чата: число или @username. В JSON принимается и строкой,
// и числом.
type ChatID string

func (c *ChatID) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*c = ChatID(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return errors.New("chat_id должен быть строкой или числом")
	}
	*c = ChatID(n.String())
	return nil
}

// Credentials — то, что не должно попадать в описание канала: токен бота и
// прокси с учётными данными.
type Credentials struct {
	Token string `json:"token"`
	// Proxy — полный адрес прокси, включая логин и пароль
	// (`socks5://user:pass@host:1080`). Перекрывает Config.Proxy.
	Proxy string `json:"proxy,omitempty"`
}

// Ошибки плагина.
var (
	ErrNoCreds  = errors.New("не задан токен бота Telegram")
	ErrBadToken = errors.New("токен бота Telegram не похож на токен (ожидается <цифры>:<строка>)")
)

var (
	chatNumRe  = regexp.MustCompile(`^-?[0-9]{1,20}$`)
	chatNameRe = regexp.MustCompile(`^@[A-Za-z][A-Za-z0-9_]{3,31}$`)
	tokenRe    = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,}$`)
)

// Plugin — канал уведомлений в чат Telegram.
type Plugin struct {
	cfg    Config
	api    *url.URL
	client *http.Client
}

var _ sdk.NotifierPlugin = (*Plugin)(nil)

// New поднимает плагин по описанию канала. В сеть не ходит: токен и чат
// проверятся первой же отправкой.
func New(raw json.RawMessage) (*Plugin, error) {
	var cfg Config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("разобрать описание канала Telegram: %w", err)
		}
	}
	cfg.ChatID = ChatID(strings.TrimSpace(string(cfg.ChatID)))
	switch {
	case cfg.ChatID == "":
		return nil, errors.New("канал Telegram: не задан chat_id")
	case !chatNumRe.MatchString(string(cfg.ChatID)) && !chatNameRe.MatchString(string(cfg.ChatID)):
		return nil, fmt.Errorf("канал Telegram: chat_id %q — не число и не @username канала", cfg.ChatID)
	case cfg.ChatID == "0" || cfg.ChatID == "-0":
		return nil, errors.New("канал Telegram: chat_id не может быть нулём")
	}
	if cfg.ThreadID < 0 {
		return nil, errors.New("канал Telegram: thread_id не может быть отрицательным")
	}
	if cfg.APIURL == "" {
		cfg.APIURL = defaultAPIURL
	}
	api, err := parseAPIURL(cfg.APIURL)
	if err != nil {
		return nil, err
	}
	// Прокси задаётся в описании канала (без учётных данных) или приходит с
	// токеном в секретах; на этапе New в сеть не ходим.
	spec, err := parseProxy(cfg.Proxy)
	if err != nil {
		return nil, err
	}
	tr, err := transport(spec)
	if err != nil {
		return nil, err
	}
	return &Plugin{
		cfg: cfg,
		api: api,
		client: &http.Client{
			Transport: tr,
			Timeout:   timeout,
			// Перенаправление не выполняем: POST с токеном в пути незачем
			// переадресовывать, а 3xx от Bot API означает чужой сервер или
			// неверный api_url.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// parseAPIURL проверяет адрес Bot API: http/https, хост, без пути, запроса
// и учётных данных — путь с токеном строит плагин.
func parseAPIURL(s string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(s), "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("адрес Bot API %q — не адрес вида https://host", s)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("адрес Bot API %q: схема должна быть https или http", s)
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("адрес Bot API %q: нужен только адрес сервера, без пути — путь /bot<токен>/… плагин строит сам", s)
	}
	if u.User != nil {
		return nil, fmt.Errorf("адрес Bot API: учётные данные в адресе не допускаются")
	}
	return u, nil
}

func (p *Plugin) Manifest() sdk.NotifierManifest {
	return sdk.NotifierManifest{
		PluginType: sdk.NotifierTelegram,
		// Разметку HTML плагин строит сам из Subject, BodyPlain и Payload.
		RichFormat: true,
		// Вложения не отправляем: только sendMessage.
		Attachments: false,
		// Ответ ok — сообщение принято сервером, а не прочитано.
		DeliveryReceipt: false,
		// Bot API ограничивает частоту (429 с retry_after).
		RateLimited: true,
	}
}

// Send отправляет сообщение в чат. Ошибка — без токена и без адреса запроса.
func (p *Plugin) Send(ctx context.Context, msg sdk.Message, creds []byte) error {
	token, err := parseToken(creds)
	if err != nil {
		return err
	}
	// Прокси мог прийти вместе с токеном: тогда клиент плагина не подходит.
	parsed, perr := parseCredentials(creds)
	if perr != nil {
		return perr
	}
	client, err := p.clientFor(parsed)
	if err != nil {
		return err
	}
	text, err := render(msg)
	if err != nil {
		return err
	}
	req := sendRequest{
		ChatID:              string(p.cfg.ChatID),
		Text:                text,
		ParseMode:           "HTML",
		MessageThreadID:     p.cfg.ThreadID,
		DisableNotification: p.cfg.Silent,
		LinkPreviewOptions:  linkPreview{IsDisabled: true},
	}
	if err := p.callWith(ctx, client, token, "sendMessage", req); err != nil {
		return fmt.Errorf("отправить в Telegram: %w", err)
	}
	return nil
}

type sendRequest struct {
	ChatID              string      `json:"chat_id"`
	Text                string      `json:"text"`
	ParseMode           string      `json:"parse_mode"`
	MessageThreadID     int64       `json:"message_thread_id,omitempty"`
	DisableNotification bool        `json:"disable_notification,omitempty"`
	LinkPreviewOptions  linkPreview `json:"link_preview_options"`
}

type linkPreview struct {
	IsDisabled bool `json:"is_disabled"`
}

// call — POST метода Bot API. ok:true — успех, иначе *APIError.
func (p *Plugin) call(ctx context.Context, token, method string, body any) error {
	return p.callWith(ctx, p.client, token, method, body)
}

// callWith — тот же вызов через заданный клиент: транспорт может отличаться,
// если прокси пришёл в секретах канала.
func (p *Plugin) callWith(ctx context.Context, client *http.Client, token, method string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("собрать запрос: %w", err)
	}
	u := *p.api
	u.Path = "/bot" + token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(b))
	if err != nil {
		// Текст ошибки разбора адреса содержит адрес — а в нём токен.
		return errors.New("не удалось собрать запрос к Bot API")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return redact(bareErr(err), token)
	}
	defer drainClose(resp.Body)

	var r apiResponse
	decErr := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(&r)
	if resp.StatusCode == http.StatusOK && decErr == nil && r.OK {
		return nil
	}
	e := &APIError{Status: resp.StatusCode}
	if decErr == nil {
		e.Code = r.ErrorCode
		e.Description = scrub(r.Description, token)
		if r.Parameters != nil {
			e.RetryAfter = r.Parameters.RetryAfter
			e.MigrateToChatID = r.Parameters.MigrateToChatID
		}
	}
	if e.Code == 0 {
		e.Code = resp.StatusCode
	}
	if e.Description == "" {
		if decErr != nil && resp.StatusCode == http.StatusOK {
			e.Description = "ответ не похож на ответ Bot API"
		} else {
			e.Description = http.StatusText(resp.StatusCode)
		}
	}
	return e
}

type apiResponse struct {
	OK          bool   `json:"ok"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
	Parameters  *struct {
		RetryAfter      int   `json:"retry_after"`
		MigrateToChatID int64 `json:"migrate_to_chat_id"`
	} `json:"parameters"`
}

// APIError — отказ Bot API. Описание — из ответа Telegram, вычищенное от
// токена; адреса запроса в нём нет.
type APIError struct {
	Status          int    // HTTP-статус ответа
	Code            int    // error_code ответа (обычно совпадает со статусом)
	Description     string // description ответа
	RetryAfter      int    // 429: через сколько секунд можно повторить
	MigrateToChatID int64  // группа стала супергруппой: её новый id
}

func (e *APIError) Error() string {
	d := strings.ToLower(e.Description)
	switch {
	case e.Code == http.StatusUnauthorized || e.Code == http.StatusNotFound:
		return fmt.Sprintf("Telegram не принял токен бота (%d: %s)", e.Code, e.Description)
	case e.Code == http.StatusTooManyRequests:
		if e.RetryAfter > 0 {
			return fmt.Sprintf("Telegram ограничил частоту отправки: повторить через %d с", e.RetryAfter)
		}
		return "Telegram ограничил частоту отправки: " + e.Description
	case e.MigrateToChatID != 0:
		return fmt.Sprintf("группа стала супергруппой: укажите в канале chat_id %d", e.MigrateToChatID)
	case strings.Contains(d, "chat not found"):
		return "чат не найден: добавьте бота в чат / напишите боту /start"
	case strings.Contains(d, "thread not found"):
		return "тема форума (thread_id) не найдена в чате"
	case e.Code == http.StatusForbidden:
		return "бот не может писать в чат (заблокирован, исключён или нет прав): " + e.Description
	default:
		return fmt.Sprintf("Telegram ответил %d: %s", e.Code, e.Description)
	}
}

// render собирает текст сообщения в разметке HTML: жирный заголовок с
// эмодзи важности, тело, курсивом — «база · класс · инстанс». Каждая часть
// экранируется отдельно и обрезается до экранирования, поэтому обрезка не
// рвёт ни теги, ни сущности.
func render(msg sdk.Message) (string, error) {
	subject := strings.TrimSpace(msg.Subject)
	if subject == "" {
		subject = strings.TrimSpace(msg.Payload[sdk.PayloadTitle])
	}
	body := strings.TrimSpace(msg.BodyPlain)
	if subject == "" && body == "" {
		return "", errors.New("отправить в Telegram: пустое сообщение — нет ни заголовка, ни текста")
	}
	var meta []string
	for _, k := range []string{sdk.PayloadSource, sdk.PayloadClass, sdk.PayloadInstance} {
		if v := strings.TrimSpace(msg.Payload[k]); v != "" {
			meta = append(meta, v)
		}
	}
	footer := strings.Join(meta, " · ")

	head := subject
	if e := severityEmoji(msg); e != "" {
		head = e + " " + head
	}
	head = cut(head, maxSubject)
	footer = cut(footer, maxFooter)

	// Видимая длина без тела: заголовок, подпись и разделители «\n\n».
	used := len16(head)
	if footer != "" {
		used += len16(footer) + 2
	}
	if body != "" {
		used += 2
	}
	body = cut(body, maxText-used)

	var b strings.Builder
	b.WriteString("<b>" + escape(head) + "</b>")
	if body != "" {
		b.WriteString("\n\n" + escape(body))
	}
	if footer != "" {
		b.WriteString("\n\n<i>" + escape(footer) + "</i>")
	}
	return b.String(), nil
}

// severityEmoji — эмодзи по важности: из Payload словами, иначе по коду.
func severityEmoji(msg sdk.Message) string {
	switch strings.ToLower(strings.TrimSpace(msg.Payload[sdk.PayloadSeverity])) {
	case "важно":
		return "❗"
	case "внимание":
		return "⚠️"
	case "к сведению":
		return "ℹ️"
	}
	switch msg.Severity {
	case sdk.SeverityHigh:
		return "❗"
	case sdk.SeverityMedium:
		return "⚠️"
	case sdk.SeverityLow:
		return "ℹ️"
	}
	return ""
}

var htmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func escape(s string) string { return htmlEscaper.Replace(s) }

// len16 — длина в единицах UTF-16, как считает Telegram.
func len16(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// cut обрезает s до limit единиц UTF-16 по границе руны, ставя «…» в конце.
func cut(s string, limit int) string {
	if len16(s) <= limit {
		return s
	}
	if limit <= 1 {
		return ""
	}
	n := 0
	for i, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if n+w > limit-1 { // место под «…»
			return strings.TrimRightFunc(s[:i], unicode.IsSpace) + "…"
		}
		n += w
	}
	return s
}

// parseToken разбирает креды {token}. Формат проверяется мягко: id бота
// цифрами, двоеточие, строка — чтобы опечатка в секрете была видна сразу,
// а токен годился в путь запроса без экранирования.
func parseToken(raw []byte) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", ErrNoCreds
	}
	var creds Credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		// Без содержимого: токен не должен утечь в лог.
		return "", errors.New("не удалось разобрать токен бота Telegram")
	}
	token := strings.TrimSpace(creds.Token)
	if token == "" {
		return "", ErrNoCreds
	}
	if !tokenRe.MatchString(token) {
		return "", ErrBadToken
	}
	return token, nil
}

// bareErr снимает с сетевой ошибки обёртку *url.Error: в ней полный адрес
// запроса, а в пути — токен. Причина (таймаут, отмена) сохраняется.
func bareErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// redact — страховка поверх bareErr: если токен всё же оказался в тексте
// ошибки, текст заменяется вычищенным. errors.Is/As по цепочке работают.
func redact(err error, token string) error {
	if err == nil || !strings.Contains(err.Error(), token) {
		return err
	}
	return &redactedError{msg: scrub(err.Error(), token), err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

func scrub(s, token string) string {
	if token == "" {
		return s
	}
	s = strings.ReplaceAll(s, token, "***")
	// Секретная часть отдельно — на случай, если её отдали без id бота.
	if _, secret, ok := strings.Cut(token, ":"); ok && secret != "" {
		s = strings.ReplaceAll(s, secret, "***")
	}
	return s
}

func drainClose(body io.ReadCloser) {
	_, _ = io.CopyN(io.Discard, body, maxResponse)
	_ = body.Close()
}
