// Package email — канал уведомлений «почта (SMTP)»: письмо оператору через
// почтовый сервер организации или внешний сервис.
//
// Основание: archikon.md §9.3, контракт sdk.NotifierPlugin (v1.26).
//
// Плагин поднимается из описания канала без секретов (сервер, отправитель,
// получатели); логин и пароль SMTP приходят в каждый Send. Каждое письмо —
// своё подключение: уведомления редки, держать сессию незачем.
//
// Шифрование по умолчанию — STARTTLS; сервер, который его не объявил, —
// ошибка, а не тихий откат на открытый текст. Пароль без TLS не уходит
// никуда, кроме локальной машины.
package email

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/archikon/archikon/pkg/sdk"
)

// Режимы шифрования (Config.TLS).
const (
	TLSStartTLS = "starttls" // STARTTLS поверх обычного подключения, обычно порт 587
	TLSImplicit = "tls"      // TLS с первого байта (SMTPS), обычно порт 465
	TLSNone     = "none"     // без шифрования: relay внутри сети, обычно порт 25
)

const (
	// maxRecipients — потолок получателей: канал уведомлений, не рассылка.
	maxRecipients = 50
	// dialTimeout — срок на установку TCP-соединения.
	dialTimeout = 15 * time.Second
	// maxSubjectRunes — длиннее тема в почтовом клиенте всё равно не видна.
	maxSubjectRunes = 200

	subjectPrefix = "[Архикон] "
)

// sendTimeout — срок на всё письмо: подключение, TLS, вход, передачу.
// Зависший сервер не должен держать очередь уведомлений. Переменная — ради тестов.
var sendTimeout = 60 * time.Second

// Config — описание канала. Секретов здесь нет: логин и пароль — в S_Secrets,
// приходят в каждый Send.
type Config struct {
	Host string `json:"host"` // имя или адрес сервера — без схемы и порта
	// Port — по умолчанию 587 для starttls, 465 для tls, 25 для none.
	Port int `json:"port,omitempty"`
	// TLS: starttls (по умолчанию), tls (неявный, SMTPS) или none.
	TLS string `json:"tls,omitempty"`
	// TLSInsecure — принять сертификат без проверки (самоподписанный на
	// внутреннем сервере). Канал шифрован, подлинность сервера не проверена:
	// выбор оператора, явный.
	TLSInsecure bool `json:"tls_insecure,omitempty"`
	// From — отправитель: «addr@host» или «Имя <addr@host>».
	From string `json:"from"`
	// To — получатели, от 1 до 50.
	To []string `json:"to"`
}

// Credentials — логин и пароль SMTP из S_Secrets. Пусто — письмо уходит без
// входа (relay внутри сети).
type Credentials struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// Plugin — канал уведомлений по почте.
type Plugin struct {
	cfg   Config
	host  string // без скобок IPv6: имя для проверки сертификата
	addr  string // host:port
	local bool   // сервер на этой же машине: вход без TLS допустим
	from  *mail.Address
	to    []*mail.Address
}

var _ sdk.NotifierPlugin = (*Plugin)(nil)

// New поднимает канал по описанию. В сеть не ходит: доступность сервера и
// вход проверятся первым же письмом.
func New(raw json.RawMessage) (*Plugin, error) {
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("разобрать описание почтового канала: %w", err)
	}
	if cfg.Host == "" {
		return nil, errors.New("для почтового канала нужен host — SMTP-сервер")
	}
	if strings.Contains(cfg.Host, "://") || strings.ContainsAny(cfg.Host, "/\\ \t\r\n") {
		return nil, fmt.Errorf("host SMTP %q — имя или адрес сервера, без схемы и пути", cfg.Host)
	}
	host := strings.TrimSuffix(strings.TrimPrefix(cfg.Host, "["), "]")
	if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return nil, fmt.Errorf("host SMTP %q: порт задаётся отдельно, полем port", cfg.Host)
	}
	if cfg.TLS == "" {
		cfg.TLS = TLSStartTLS
	}
	port := cfg.Port
	switch cfg.TLS {
	case TLSStartTLS:
		if port == 0 {
			port = 587
		}
	case TLSImplicit:
		if port == 0 {
			port = 465
		}
	case TLSNone:
		if cfg.TLSInsecure {
			// Оператор, скорее всего, думает, что включил шифрование, — а
			// письмо и пароль пошли бы открытым текстом.
			return nil, errors.New("tls_insecure при tls=none ничего не значит: соединение не шифруется вовсе")
		}
		if port == 0 {
			port = 25
		}
	default:
		return nil, fmt.Errorf("tls SMTP %q: допустимо %s (по умолчанию), %s или %s", cfg.TLS, TLSStartTLS, TLSImplicit, TLSNone)
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("порт SMTP %d вне диапазона 1–65535", cfg.Port)
	}

	if cfg.From == "" {
		return nil, errors.New("для почтового канала нужен from — адрес отправителя")
	}
	from, err := parseAddress(cfg.From)
	if err != nil {
		return nil, fmt.Errorf("адрес отправителя: %w", err)
	}
	if len(cfg.To) == 0 {
		return nil, errors.New("для почтового канала нужен хотя бы один получатель (to)")
	}
	if len(cfg.To) > maxRecipients {
		return nil, fmt.Errorf("получателей %d, допустимо не больше %d", len(cfg.To), maxRecipients)
	}
	to := make([]*mail.Address, 0, len(cfg.To))
	seen := make(map[string]bool, len(cfg.To))
	for i, s := range cfg.To {
		a, err := parseAddress(s)
		if err != nil {
			return nil, fmt.Errorf("получатель №%d: %w", i+1, err)
		}
		key := strings.ToLower(a.Address)
		if seen[key] {
			continue // дубль — одно письмо, а не два
		}
		seen[key] = true
		to = append(to, a)
	}

	return &Plugin{
		cfg:   cfg,
		host:  host,
		addr:  net.JoinHostPort(host, strconv.Itoa(port)),
		local: isLocalhost(host),
		from:  from,
		to:    to,
	}, nil
}

// parseAddress разбирает один адрес. Перевод строки и прочие управляющие
// символы отвергаем сразу: адрес попадает и в заголовок, и в команду SMTP.
func parseAddress(s string) (*mail.Address, error) {
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("%q: управляющие символы в адресе", s)
	}
	a, err := mail.ParseAddress(s)
	if err != nil {
		return nil, fmt.Errorf("%q — не почтовый адрес: %w", s, err)
	}
	if strings.IndexFunc(a.Name, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("%q: управляющие символы в имени", s)
	}
	return a, nil
}

func isLocalhost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (p *Plugin) Manifest() sdk.NotifierManifest {
	return sdk.NotifierManifest{
		PluginType: sdk.NotifierEmail,
		// Письмо — text/plain: читается в любом клиенте и не нуждается в рендере.
		RichFormat: false,
		// Вложения ядро пока не шлёт; квитанций о доставке SMTP не даёт.
		Attachments:     false,
		DeliveryReceipt: false,
		// Лимиты у почтовых серверов есть, но на редкие алерты их не хватит.
		RateLimited: false,
	}
}

// Send отправляет одно письмо всем получателям канала. Срок — по контексту и
// не дольше sendTimeout на всё письмо.
func (p *Plugin) Send(ctx context.Context, msg sdk.Message, raw []byte) error {
	creds, err := parseCreds(raw)
	if err != nil {
		return err
	}
	auth := creds.User != ""
	if auth && p.cfg.TLS == TLSNone && !p.local {
		return fmt.Errorf("SMTP-сервер %s: вход без шифрования отправил бы пароль открытым текстом — "+
			"включите tls (starttls или tls) или уберите логин, если сервер пускает без входа", p.addr)
	}
	body, err := p.compose(msg, time.Now())
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	err = p.deliver(ctx, creds, auth, body)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("отправить письмо через %s: %w (%v)", p.addr, ctxErr, err)
		}
		return err
	}
	return nil
}

// deliver — сам разговор с сервером. Ошибки — с кодом и текстом ответа
// сервера: пароля в них нет (net/smtp шлёт его, но в ошибку не кладёт).
func (p *Plugin) deliver(ctx context.Context, creds Credentials, auth bool, body []byte) error {
	d := net.Dialer{Timeout: dialTimeout}
	conn, err := d.DialContext(ctx, "tcp", p.addr)
	if err != nil {
		return fmt.Errorf("подключиться к SMTP-серверу %s: %w", p.addr, err)
	}
	defer conn.Close()
	// Срок ставится на голый сокет: он же действует и под TLS. Отмена
	// контекста сдвигает срок в прошлое — любое ожидание сервера обрывается.
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	tlsCfg := &tls.Config{
		ServerName: p.host,
		// Без проверки — только по явному выбору оператора (tls_insecure).
		InsecureSkipVerify: p.cfg.TLSInsecure, //nolint:gosec // выбор оператора
		MinVersion:         tls.VersionTLS12,
	}
	var nc net.Conn = conn
	if p.cfg.TLS == TLSImplicit {
		nc = tls.Client(conn, tlsCfg)
	}
	c, err := smtp.NewClient(nc, p.host)
	if err != nil {
		return fmt.Errorf("подключиться к SMTP-серверу %s: %w", p.addr, tlsHint(err))
	}
	defer c.Close()

	if err := c.Hello(helloName()); err != nil {
		return fmt.Errorf("SMTP-сервер %s: приветствие: %w", p.addr, err)
	}
	if p.cfg.TLS == TLSStartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return fmt.Errorf("SMTP-сервер %s не предлагает STARTTLS — "+
				"проверьте порт или выберите tls (SMTPS) либо none", p.addr)
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("SMTP-сервер %s: STARTTLS: %w", p.addr, tlsHint(err))
		}
	}

	if auth {
		a, err := chooseAuth(c, creds)
		if err != nil {
			return fmt.Errorf("SMTP-сервер %s: %w", p.addr, err)
		}
		if err := c.Auth(a); err != nil {
			return fmt.Errorf("войти на SMTP-сервер %s как %s: %w", p.addr, creds.User, err)
		}
	}

	if err := c.Mail(p.from.Address); err != nil {
		return fmt.Errorf("SMTP-сервер %s не принял отправителя %s: %w", p.addr, p.from.Address, err)
	}
	for _, rcpt := range p.to {
		if err := c.Rcpt(rcpt.Address); err != nil {
			return fmt.Errorf("SMTP-сервер %s не принял получателя %s: %w", p.addr, rcpt.Address, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("SMTP-сервер %s: DATA: %w", p.addr, err)
	}
	if _, err := w.Write(body); err != nil {
		_ = w.Close()
		return fmt.Errorf("передать письмо на %s: %w", p.addr, err)
	}
	// Здесь сервер отвечает, принял ли письмо: отказ (спам-фильтр, размер)
	// приходит именно сюда.
	if err := w.Close(); err != nil {
		return fmt.Errorf("SMTP-сервер %s не принял письмо: %w", p.addr, err)
	}
	// Письмо принято — ответ на QUIT уже ничего не меняет.
	_ = c.Quit()
	return nil
}

// chooseAuth — PLAIN, если сервер его объявил, иначе LOGIN. Сервер без AUTH
// при заданном логине — ошибка: оператор ждёт входа, а не тихого relay.
func chooseAuth(c *smtp.Client, creds Credentials) (smtp.Auth, error) {
	ok, params := c.Extension("AUTH")
	if !ok {
		return nil, errors.New("сервер не предлагает вход (AUTH), а логин задан — " +
			"уберите логин, если сервер пускает без входа")
	}
	var plain, login bool
	for _, m := range strings.Fields(strings.ToUpper(params)) {
		switch m {
		case "PLAIN":
			plain = true
		case "LOGIN":
			login = true
		}
	}
	switch {
	case plain:
		return &plainAuth{user: creds.User, pass: creds.Password}, nil
	case login:
		return &loginAuth{user: creds.User, pass: creds.Password}, nil
	}
	return nil, fmt.Errorf("сервер предлагает вход только способами %q, а плагин умеет PLAIN и LOGIN", params)
}

// plainAuth — AUTH PLAIN (RFC 4616). Свой, а не smtp.PlainAuth: тот сам
// решает, где пускать без TLS; здесь это решено до подключения.
type plainAuth struct{ user, pass string }

func (a *plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.pass), nil
}

func (a *plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("неожиданный запрос сервера при входе PLAIN")
	}
	return nil, nil
}

// loginAuth — AUTH LOGIN: устаревший, но единственный у части серверов
// (старые Exchange). Сервер спрашивает «Username:», потом «Password:».
type loginAuth struct {
	user, pass string
	step       int
}

func (a *loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	a.step = 0
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	a.step++
	switch {
	case strings.HasPrefix(prompt, "user"):
		return []byte(a.user), nil
	case strings.HasPrefix(prompt, "pass"):
		return []byte(a.pass), nil
	case a.step == 1:
		return []byte(a.user), nil
	case a.step == 2:
		return []byte(a.pass), nil
	}
	// Текст запроса — от сервера, пароля в нём нет.
	return nil, fmt.Errorf("неожиданный запрос сервера при входе LOGIN: %q", prompt)
}

// compose собирает письмо: заголовки и тело text/plain в base64. Всё, что
// пришло снаружи, в заголовки попадает только закодированным (RFC 2047) или
// провалидированным — перевод строки заголовок не разорвёт.
func (p *Plugin) compose(msg sdk.Message, now time.Time) ([]byte, error) {
	if strings.TrimSpace(msg.BodyPlain) == "" && msg.Subject == "" {
		return nil, errors.New("пустое уведомление: нет ни темы, ни текста")
	}
	to := make([]string, len(p.to))
	for i, a := range p.to {
		to[i] = a.String()
	}

	var b strings.Builder
	header := func(name, value string) {
		b.WriteString(name)
		b.WriteString(": ")
		b.WriteString(value)
		b.WriteString("\r\n")
	}
	header("From", p.from.String())
	header("To", strings.Join(to, ",\r\n "))
	header("Subject", encodeSubject(p.subject(msg)))
	header("Date", now.Format(time.RFC1123Z))
	header("Message-ID", messageID(msg.ID))
	header("MIME-Version", "1.0")
	header("Content-Type", "text/plain; charset=UTF-8")
	header("Content-Transfer-Encoding", "base64")
	header("Auto-Submitted", "auto-generated") // RFC 3834: автоответчики не отвечают
	b.WriteString("\r\n")

	enc := base64.StdEncoding.EncodeToString([]byte(renderBody(msg)))
	for len(enc) > 76 {
		b.WriteString(enc[:76])
		b.WriteString("\r\n")
		enc = enc[76:]
	}
	if enc != "" {
		b.WriteString(enc)
		b.WriteString("\r\n")
	}
	return []byte(b.String()), nil
}

// subject — тема письма: префикс Архикона, пометка важного, сама тема одной
// строкой без управляющих символов.
func (p *Plugin) subject(msg sdk.Message) string {
	s := msg.Subject
	if s == "" {
		s = msg.Payload[sdk.PayloadTitle]
	}
	s = oneLine(s)
	if r := []rune(s); len(r) > maxSubjectRunes {
		s = string(r[:maxSubjectRunes-1]) + "…"
	}
	prefix := subjectPrefix
	if msg.Payload[sdk.PayloadSeverity] == "важно" {
		prefix += "ВАЖНО: "
	}
	return prefix + s
}

// oneLine заменяет управляющие символы (CR, LF, табуляцию…) пробелом и
// схлопывает повторы: тема — одна строка.
func oneLine(s string) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// encodeSubject кодирует тему по RFC 2047 и переносит длинную на строки
// продолжения между закодированными словами: пробел между ними при
// раскодировании пропадает.
func encodeSubject(s string) string {
	enc := mime.BEncoding.Encode("UTF-8", s)
	return strings.ReplaceAll(enc, "?= =?", "?=\r\n =?")
}

// messageID — «<id@archikon>». В id-left допустимы не все символы: лишние
// выбрасываем, пустой — случайный.
func messageID(id string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			return r
		case r == '-' || r == '.' || r == '_':
			return r
		}
		return -1
	}, id)
	clean = strings.Trim(clean, ".")
	if clean == "" || strings.Contains(clean, "..") {
		var b [12]byte
		_, _ = rand.Read(b[:])
		clean = hex.EncodeToString(b[:])
	}
	return "<" + clean + "@archikon>"
}

// renderBody — текст письма: BodyPlain и под чертой строка фактов из
// Payload (класс, важность, инстанс, время), если ядро их дало. Переводы
// строк — CRLF, как требует text/plain в письме.
func renderBody(msg sdk.Message) string {
	text := strings.ToValidUTF8(msg.BodyPlain, "�")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimRight(text, "\n")

	var facts []string
	add := func(label, value string) {
		if v := oneLine(value); v != "" {
			facts = append(facts, label+": "+v)
		}
	}
	add("класс", msg.Payload[sdk.PayloadClass])
	add("важность", msg.Payload[sdk.PayloadSeverity])
	add("база", msg.Payload[sdk.PayloadSource])
	add("инстанс", msg.Payload[sdk.PayloadInstance])
	if at := msg.Payload[sdk.PayloadAt]; at != "" {
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			at = t.Format("2006-01-02 15:04:05 -07:00")
		}
		add("время", at)
	}
	if len(facts) > 0 {
		if text != "" {
			text += "\n\n"
		}
		text += "-- \n" + strings.Join(facts, "; ")
	}
	return strings.ReplaceAll(text, "\n", "\r\n") + "\r\n"
}

// helloName — имя машины для EHLO. Не годится как имя домена — «localhost»:
// серверы его принимают, а кривое имя иной отвергает.
func helloName() string {
	h, err := os.Hostname()
	if err != nil || h == "" || len(h) > 253 {
		return "localhost"
	}
	for _, r := range h {
		if !(r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) || r == '-' || r == '.') {
			return "localhost"
		}
	}
	return h
}

func parseCreds(raw []byte) (Credentials, error) {
	var c Credentials
	if len(raw) == 0 {
		return c, nil
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		// Без содержимого: пароль не должен утечь в лог.
		return Credentials{}, errors.New("не удалось разобрать логин и пароль SMTP")
	}
	if strings.ContainsAny(c.User, "\x00\r\n") || strings.ContainsAny(c.Password, "\x00\r\n") {
		return Credentials{}, errors.New("логин или пароль SMTP содержит недопустимые символы")
	}
	return c, nil
}

// tlsHint добавляет к отказу проверки сертификата, что с ним делать:
// английское «x509: certificate signed by unknown authority» оператору
// ничего не говорит. Исходная ошибка сохраняется.
func tlsHint(err error) error {
	var (
		unknown x509.UnknownAuthorityError
		host    x509.HostnameError
		invalid x509.CertificateInvalidError
	)
	switch {
	case errors.As(err, &unknown):
		return fmt.Errorf("сертификат сервера подписан неизвестным центром (самоподписанный?) — "+
			"если доверяете серверу, включите «не проверять сертификат»: %w", err)
	case errors.As(err, &host):
		return fmt.Errorf("сертификат выдан на другое имя — укажите сервер так, как в сертификате: %w", err)
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return fmt.Errorf("срок сертификата сервера истёк: %w", err)
	}
	return err
}
