// Package max — канал уведомлений «MAX» (мессенджер MAX) поверх Bot API
// платформы MAX (https://dev.max.ru/docs-api/methods/POST/messages).
//
// Основание: archikon.md §9.3, контракт sdk.NotifierPlugin.
//
// Плагин поднимается из описания канала без секретов (чат или пользователь,
// адрес API); токен бота приходит в каждый Send из S_Secrets и уходит только
// в заголовке Authorization — передачу токена параметром access_token MAX
// больше не поддерживает. В адресе запроса токена нет, но сетевые ошибки всё
// равно снимаются с *url.Error, а тексты ошибок вычищаются от токена.
package max

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/archikon/archikon/pkg/sdk"
)

const (
	// defaultAPIURL — адрес Bot API MAX. С 19.07.2026 боты ходят на
	// platform-api2.max.ru вместо platform-api.max.ru (история изменений API).
	defaultAPIURL = "https://platform-api2.max.ru"

	messagesEndpoint = "/messages"

	// maxText — лимит поля text у POST /messages: «до 4000 символов».
	// Считает ли MAX разметку, документация не говорит, поэтому в лимит
	// входит весь текст с тегами — так строже.
	maxText = 4000
	// maxSubject и maxFooter — потолки заголовка и подписи (видимых рун):
	// тело получает всё остальное, и заголовок-простыня его не вытеснит.
	maxSubject = 1000
	maxFooter  = 500

	// maxResponse — потолок ответа API: ответ на POST /messages — килобайты.
	maxResponse = 64 << 10

	timeout = 30 * time.Second
)

// Config — описание канала. Секретов здесь нет: токен бота — в S_Secrets.
// Задаётся ровно одно из chat_id и user_id.
type Config struct {
	// ChatID — id группового чата или канала (query chat_id). У групповых
	// чатов MAX id отрицательный.
	ChatID *int64 `json:"chat_id,omitempty"`
	// UserID — id пользователя для личного диалога с ботом (query user_id).
	UserID *int64 `json:"user_id,omitempty"`
	// APIURL — адрес Bot API: прокси или иной адрес платформы. Схема http или
	// https, хост и при необходимости префикс пути; без запроса и учётных
	// данных. По умолчанию https://platform-api2.max.ru.
	APIURL string `json:"api_url,omitempty"`
}

// Credentials — токен бота из S_Secrets.
type Credentials struct {
	Token string `json:"token"`
}

// Ошибки плагина.
var (
	ErrNoCreds  = errors.New("не задан токен бота MAX")
	ErrBadToken = errors.New("токен бота MAX содержит недопустимые символы")
)

// Plugin — канал уведомлений в чат или личный диалог MAX.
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
			return nil, fmt.Errorf("разобрать описание канала MAX: %w", err)
		}
	}
	switch {
	case cfg.ChatID != nil && cfg.UserID != nil:
		return nil, errors.New("канал MAX: задайте что-то одно — chat_id (чат, канал) или user_id (личный диалог)")
	case cfg.ChatID == nil && cfg.UserID == nil:
		return nil, errors.New("канал MAX: не задан ни chat_id, ни user_id")
	case cfg.ChatID != nil && *cfg.ChatID == 0:
		return nil, errors.New("канал MAX: chat_id не может быть нулём")
	case cfg.UserID != nil && *cfg.UserID <= 0:
		return nil, errors.New("канал MAX: user_id должен быть положительным")
	}
	if cfg.APIURL == "" {
		cfg.APIURL = defaultAPIURL
	}
	api, err := parseAPIURL(cfg.APIURL)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          4,
	}
	return &Plugin{
		cfg: cfg,
		api: api,
		client: &http.Client{
			Transport: tr,
			Timeout:   timeout,
			// Перенаправление не выполняем: POST с токеном незачем
			// переадресовывать, а 3xx означает чужой сервер или неверный api_url.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// parseAPIURL проверяет адрес Bot API: http/https, хост; префикс пути
// допустим (прокси), запрос, фрагмент и учётные данные — нет.
func parseAPIURL(s string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(s), "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("адрес Bot API MAX %q — не адрес вида https://host", s)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("адрес Bot API MAX %q: схема должна быть https или http", s)
	}
	if u.User != nil {
		return nil, errors.New("адрес Bot API MAX: учётные данные в адресе не допускаются — токен задаётся секретом канала")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("адрес Bot API MAX %q: без параметров запроса — токен задаётся секретом канала, получатель — chat_id/user_id", s)
	}
	return u, nil
}

func (p *Plugin) Manifest() sdk.NotifierManifest {
	return sdk.NotifierManifest{
		PluginType: sdk.NotifierMAX,
		// Разметку HTML плагин строит сам из Subject, BodyPlain и Payload.
		RichFormat: true,
		// Вложения не отправляем: только текст.
		Attachments: false,
		// Ответ 200 — сообщение принято сервером, а не прочитано.
		DeliveryReceipt: false,
		// MAX ограничивает частоту (30 rps на бота, 2 сообщения в секунду
		// в один чат; при превышении — 429).
		RateLimited: true,
	}
}

// Send отправляет сообщение. Ошибка — без токена и без адреса запроса.
func (p *Plugin) Send(ctx context.Context, msg sdk.Message, creds []byte) error {
	token, err := parseToken(creds)
	if err != nil {
		return err
	}
	text, err := render(msg)
	if err != nil {
		return err
	}
	q := url.Values{"disable_link_preview": {"true"}}
	if p.cfg.ChatID != nil {
		q.Set("chat_id", strconv.FormatInt(*p.cfg.ChatID, 10))
	} else {
		q.Set("user_id", strconv.FormatInt(*p.cfg.UserID, 10))
	}
	if err := p.call(ctx, token, q, newMessageBody{Text: text, Format: "html"}); err != nil {
		return fmt.Errorf("отправить в MAX: %w", err)
	}
	return nil
}

// newMessageBody — тело POST /messages (объект NewMessageBody).
type newMessageBody struct {
	Text   string `json:"text"`
	Format string `json:"format"`
}

// call — POST /messages. 2xx с объектом message — успех, иначе *APIError.
func (p *Plugin) call(ctx context.Context, token string, q url.Values, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("собрать запрос: %w", err)
	}
	u := *p.api
	u.Path += messagesEndpoint
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("собрать запрос: %w", err)
	}
	// Схема в заголовке — голый токен, без «Bearer» (так в документации).
	req.Header.Set("Authorization", token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return redact(bareErr(err), token)
	}
	defer drainClose(resp.Body)

	var r apiResponse
	decErr := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(&r)
	if resp.StatusCode/100 == 2 {
		if decErr == nil && len(r.Message) > 0 && string(r.Message) != "null" {
			return nil
		}
		return &APIError{Status: resp.StatusCode, Message: "ответ не похож на ответ Bot API MAX"}
	}
	e := &APIError{Status: resp.StatusCode}
	if decErr == nil {
		e.Code = scrub(r.Code, token)
		// В ответе об ошибке message — строка; объект бывает только у успеха.
		var m string
		if json.Unmarshal(r.Message, &m) == nil {
			e.Message = scrub(m, token)
		}
		if e.Message == "" {
			e.Message = scrub(r.Error, token)
		}
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	if v := strings.TrimSpace(resp.Header.Get("Retry-After")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			e.RetryAfter = n
		}
	}
	return e
}

// apiResponse — ответ API: при успехе {message: {…}}, при отказе
// {code, message} (схема Error официальной библиотеки, поле error — запасное).
type apiResponse struct {
	Message json.RawMessage `json:"message"`
	Code    string          `json:"code"`
	Error   string          `json:"error"`
}

// APIError — отказ Bot API MAX. Код и сообщение — из ответа сервера,
// вычищенные от токена; адреса запроса в них нет.
type APIError struct {
	Status     int    // HTTP-статус ответа
	Code       string // поле code ответа (например, «chat.not.found»), если есть
	Message    string // поле message ответа
	RetryAfter int    // 429: заголовок Retry-After, секунды; 0 — не сказано
}

func (e *APIError) Error() string {
	detail := e.Message
	if e.Code != "" && !strings.Contains(e.Message, e.Code) {
		detail = e.Code + ": " + e.Message
	}
	c := strings.ToLower(e.Code + " " + e.Message)
	switch {
	case e.Status == http.StatusUnauthorized:
		return fmt.Sprintf("MAX: токен бота не принят (%d: %s)", e.Status, detail)
	case e.Status == http.StatusTooManyRequests:
		if e.RetryAfter > 0 {
			return fmt.Sprintf("MAX ограничил частоту отправки: повторить через %d с", e.RetryAfter)
		}
		return fmt.Sprintf("MAX ограничил частоту отправки: повторить позже (%s)", detail)
	case e.Status == http.StatusNotFound || strings.Contains(c, "not.found") || strings.Contains(c, "not found"):
		return fmt.Sprintf("MAX: чат или пользователь не найден — проверьте chat_id/user_id, добавьте бота в чат или напишите боту первым (%d: %s)", e.Status, detail)
	case e.Status == http.StatusForbidden:
		return fmt.Sprintf("MAX: токен бота не принят или бот не допущен в чат (исключён, заблокирован, нет прав писать) (%d: %s)", e.Status, detail)
	case e.Status == http.StatusServiceUnavailable:
		return fmt.Sprintf("MAX временно недоступен: повторить позже (%d: %s)", e.Status, detail)
	default:
		return fmt.Sprintf("MAX ответил %d: %s", e.Status, detail)
	}
}

// render собирает текст сообщения в разметке HTML: жирный заголовок с
// эмодзи важности, тело, курсивом — «база · класс · инстанс». Каждая часть
// экранируется отдельно и обрезается с учётом экранирования, поэтому обрезка
// не рвёт ни теги, ни сущности, а итог с тегами не длиннее maxText рун.
func render(msg sdk.Message) (string, error) {
	subject := strings.TrimSpace(msg.Subject)
	if subject == "" {
		subject = strings.TrimSpace(msg.Payload[sdk.PayloadTitle])
	}
	body := strings.TrimSpace(msg.BodyPlain)
	if subject == "" && body == "" {
		return "", errors.New("отправить в MAX: пустое сообщение — нет ни заголовка, ни текста")
	}
	var meta []string
	for _, k := range []string{sdk.PayloadSource, sdk.PayloadClass, sdk.PayloadInstance} {
		if v := strings.TrimSpace(msg.Payload[k]); v != "" {
			meta = append(meta, v)
		}
	}

	head := subject
	if e := severityEmoji(msg); e != "" {
		head = e + " " + head
	}
	head = escape(cut(head, maxSubject))
	footer := escape(cut(strings.Join(meta, " · "), maxFooter))

	var b strings.Builder
	b.WriteString("<b>" + head + "</b>")
	if footer != "" {
		footer = "\n\n<i>" + footer + "</i>"
	}
	if body != "" {
		budget := maxText - utf8.RuneCountInString(b.String()) - utf8.RuneCountInString(footer) - 2
		if s := cutEscaped(body, budget); s != "" {
			b.WriteString("\n\n" + s)
		}
	}
	b.WriteString(footer)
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

// escapeRune — HTML-сущность для спецсимвола или пусто, если руна идёт как есть.
func escapeRune(r rune) string {
	switch r {
	case '&':
		return "&amp;"
	case '<':
		return "&lt;"
	case '>':
		return "&gt;"
	}
	return ""
}

func escape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if e := escapeRune(r); e != "" {
			b.WriteString(e)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// cut обрезает s до limit рун по границе руны, ставя «…» в конце.
func cut(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	if limit <= 1 {
		return ""
	}
	n := 0
	for i := range s {
		if n == limit-1 { // место под «…»
			return strings.TrimRightFunc(s[:i], unicode.IsSpace) + "…"
		}
		n++
	}
	return s
}

// cutEscaped экранирует s и обрезает так, чтобы результат (с «…», если
// обрезано) был не длиннее limit рун. Сущность не разрывается.
func cutEscaped(s string, limit int) string {
	full := escape(s)
	if utf8.RuneCountInString(full) <= limit {
		return full
	}
	if limit <= 1 {
		return ""
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		piece := escapeRune(r)
		w := len(piece)
		if piece == "" {
			w = 1
		}
		if n+w > limit-1 { // место под «…»
			break
		}
		if piece != "" {
			b.WriteString(piece)
		} else {
			b.WriteRune(r)
		}
		n += w
	}
	return strings.TrimRightFunc(b.String(), unicode.IsSpace) + "…"
}

// parseToken разбирает креды {token}. Формат токена MAX не описан, поэтому
// проверяется только годность для заголовка: видимые ASCII без пробелов.
func parseToken(raw []byte) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", ErrNoCreds
	}
	var creds Credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		// Без содержимого: токен не должен утечь в лог.
		return "", errors.New("не удалось разобрать токен бота MAX")
	}
	token := strings.TrimSpace(creds.Token)
	if token == "" {
		return "", ErrNoCreds
	}
	for i := 0; i < len(token); i++ {
		if token[i] <= ' ' || token[i] >= 0x7f {
			return "", ErrBadToken
		}
	}
	return token, nil
}

// bareErr снимает с сетевой ошибки обёртку *url.Error: в ней полный адрес
// запроса. Токена там нет (он в заголовке), но адрес в журнал незачем.
// Причина (таймаут, отмена) сохраняется.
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
	return strings.ReplaceAll(s, token, "***")
}

func drainClose(body io.ReadCloser) {
	_, _ = io.CopyN(io.Discard, body, maxResponse)
	_ = body.Close()
}
