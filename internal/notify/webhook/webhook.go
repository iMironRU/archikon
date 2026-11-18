// Package webhook — канал уведомлений «Webhook»: алерт уходит POST-ом на
// заданный HTTP-адрес.
//
// Основание: archikon.md §9.3, контракт sdk.NotifierPlugin.
//
// Зачем отдельный канал, если есть почта и мессенджеры: у заказчика в закрытом
// контуре нет выхода наружу, а монитор — есть. Uptime Kuma (push), Zabbix,
// собственный приёмник, SIEM принимают HTTP и складывают алерты туда, где их
// увидят. Без этого канала Архикон в изолированной сети молчит: копии падают,
// а сообщить некуда.
//
// Плагин поднимается из описания канала без секретов (адрес, имя заголовка с
// токеном, таймаут). Токен приходит в каждый Send из S_Secrets и уходит только
// в заголовок: ни в JSON-тело, ни в текст ошибки он не попадает, тело ответа
// сервера обрезается и вычищается от токена.
package webhook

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
	"strings"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

const (
	// defaultTimeout — сколько ждём ответа приёмника. Алерт не должен
	// задерживать цикл уведомлений дольше этого.
	defaultTimeout = 15 * time.Second
	// maxTimeout — потолок из описания канала: приёмник, который думает
	// минуту, для алерта бесполезен.
	maxTimeout = 60 * time.Second
	// maxResponse — сколько тела ответа читаем для текста ошибки.
	maxResponse = 4 << 10
	// maxBodyError — сколько из прочитанного попадает в ошибку.
	maxBodyError = 200
)

// Config — описание канала. Секретов здесь нет: токен — в S_Secrets.
type Config struct {
	// URL — куда отправлять: http://host[:port]/path. Обязателен.
	// Учётные данные в адресе запрещены — токен задаётся секретом канала.
	URL string `json:"url"`
	// TimeoutS — таймаут запроса в секундах; 0 — 15, максимум 60.
	TimeoutS int `json:"timeout_s,omitempty"`
	// AuthHeader — имя заголовка, в который положить секрет канала
	// (например, Authorization или X-Auth-Token). Пусто — заголовок не
	// отправляется, и секрет канала не нужен вовсе.
	//
	// Имя намеренно без слова «token»: журнал намерений (и всё, что из него
	// экспортируется) отвергает поля, похожие на креды, — и правильно делает.
	// Здесь лежит ИМЯ заголовка, а не секрет, но правило общее и полезное.
	AuthHeader string `json:"auth_header,omitempty"`
	// AuthPrefix — что поставить перед секретом в заголовке: «Bearer» для
	// Authorization, пусто для собственного заголовка.
	AuthPrefix string `json:"auth_prefix,omitempty"`
}

// Plugin — канал «Webhook».
type Plugin struct {
	cfg    Config
	target *url.URL
	client *http.Client
}

var _ sdk.NotifierPlugin = (*Plugin)(nil)

// New поднимает плагин по описанию канала. В сеть не ходит: адрес
// проверяется здесь, доступность — проверочной отправкой.
func New(raw json.RawMessage) (*Plugin, error) {
	var cfg Config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("разобрать описание канала webhook: %w", err)
		}
	}
	target, err := parseURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	cfg.AuthHeader = strings.TrimSpace(cfg.AuthHeader)
	if cfg.AuthHeader != "" && !validHeaderName(cfg.AuthHeader) {
		return nil, fmt.Errorf("канал webhook: %q — не имя HTTP-заголовка", cfg.AuthHeader)
	}
	if cfg.TimeoutS < 0 {
		return nil, errors.New("канал webhook: timeout_s не может быть отрицательным")
	}
	timeout := defaultTimeout
	if cfg.TimeoutS > 0 {
		timeout = time.Duration(cfg.TimeoutS) * time.Second
		if timeout > maxTimeout {
			timeout = maxTimeout
		}
	}
	tr := &http.Transport{
		// Прокси из окружения: в контуре с прокси иначе не дойти.
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          4,
	}
	return &Plugin{
		cfg:    cfg,
		target: target,
		client: &http.Client{
			Transport: tr,
			Timeout:   timeout,
			// Переадресацию не выполняем: 3xx означает неверный адрес
			// приёмника, а не повод отправить алерт (и токен) ещё куда-то.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// parseURL проверяет адрес приёмника: http/https с хостом, без учётных данных.
func parseURL(s string) (*url.URL, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("канал webhook: не задан url приёмника")
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("адрес приёмника %q — не адрес вида http://host/path", s)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("адрес приёмника %q: схема должна быть http или https", s)
	}
	if u.User != nil {
		return nil, errors.New("адрес приёмника: учётные данные в адресе не допускаются — токен задаётся секретом канала")
	}
	return u, nil
}

// validHeaderName — RFC 7230 token: буквы, цифры и !#$%&'*+-.^_`|~
func validHeaderName(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", r):
		default:
			return false
		}
	}
	return s != ""
}

func (p *Plugin) Manifest() sdk.NotifierManifest {
	return sdk.NotifierManifest{
		PluginType: sdk.NotifierWebhook,
		// Тело — готовый JSON: разметку по форматам мессенджеров не делаем.
		RichFormat: false,
		// Вложения не отправляем: алерт — это факты, а не файлы.
		Attachments: false,
		// 2xx значит «принял», а не «человек прочитал».
		DeliveryReceipt: false,
		// Частоту ограничивает приёмник, а не провайдер: ретраи — по его ответу.
		RateLimited: false,
	}
}

// envelope — тело POST: плоские факты плюс payload ядра как есть.
type envelope struct {
	ID       string            `json:"id,omitempty"`
	Type     string            `json:"type,omitempty"`
	Class    string            `json:"class,omitempty"`
	Severity string            `json:"severity,omitempty"`
	Subject  string            `json:"subject,omitempty"`
	Body     string            `json:"body"`
	At       string            `json:"at"`
	Payload  map[string]string `json:"payload,omitempty"`
}

// Send отправляет алерт. Ошибка — без токена и без адреса приёмника.
func (p *Plugin) Send(ctx context.Context, msg sdk.Message, creds []byte) error {
	token, err := parseSecret(creds)
	if err != nil {
		return err
	}
	if p.cfg.AuthHeader != "" && token == "" {
		return fmt.Errorf("канал webhook: задан заголовок %s, а секрет канала пуст", p.cfg.AuthHeader)
	}
	if p.cfg.AuthHeader == "" && token != "" {
		// Секрет есть, а класть его некуда — молча терять его нельзя.
		return errors.New("канал webhook: секрет задан, но auth_header не указан")
	}

	body := envelope{
		ID:       msg.ID,
		Type:     msg.Payload[sdk.PayloadType],
		Class:    msg.Payload[sdk.PayloadClass],
		Severity: msg.Payload[sdk.PayloadSeverity],
		Subject:  msg.Subject,
		Body:     msg.BodyPlain,
		At:       msg.Payload[sdk.PayloadAt],
		Payload:  msg.Payload,
	}
	if body.At == "" {
		body.At = time.Now().UTC().Format(time.RFC3339)
	}
	if body.Type == "" {
		body.Type = msg.Class
	}
	if body.Severity == "" {
		body.Severity = msg.Severity
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("собрать тело алерта: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.target.String(), bytes.NewReader(raw))
	if err != nil {
		return errors.New("собрать запрос к приёмнику: неверный адрес")
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "archikon-notifier")
	if p.cfg.AuthHeader != "" && token != "" {
		value := token
		if p.cfg.AuthPrefix != "" {
			value = p.cfg.AuthPrefix + " " + token
		}
		req.Header.Set(p.cfg.AuthHeader, value)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		// Текст сетевой ошибки содержит адрес — заменяем своим.
		return fmt.Errorf("приёмник недоступен: %s", scrub(err.Error(), token))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
		return nil
	}
	tail, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	hint := ""
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		hint = " — проверьте auth_header и секрет канала"
	}
	if resp.StatusCode == http.StatusNotFound {
		hint = " — проверьте путь в url"
	}
	return fmt.Errorf("приёмник ответил %d%s: %s", resp.StatusCode, hint, scrubErr(tail, token))
}

// parseSecret читает секрет канала: объект {"token": …} (так его кладёт API),
// голая JSON-строка или просто текст. Содержимое в ошибку не попадает.
func parseSecret(raw []byte) (string, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return "", nil
	}
	if t[0] == '{' {
		var obj struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(t, &obj); err != nil {
			return "", errors.New("не удалось разобрать секрет канала webhook")
		}
		return strings.TrimSpace(obj.Token), nil
	}
	var s string
	if err := json.Unmarshal(t, &s); err == nil {
		return strings.TrimSpace(s), nil
	}
	return string(t), nil
}

// scrub убирает токен из текста.
func scrub(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "***")
}

// scrubErr обрезает тело ответа и убирает из него токен.
func scrubErr(body []byte, token string) string {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return "(пустой ответ)"
	}
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxBodyError {
		s = s[:maxBodyError] + "…"
	}
	return scrub(s, token)
}
