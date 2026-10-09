package email

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime"
	"net"
	"net/mail"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

const (
	testUser = "archikon@corp.local"
	testPass = "секрет-пароль-42"
)

var goodCreds, _ = json.Marshal(Credentials{User: testUser, Password: testPass})

func TestConfigValidation(t *testing.T) {
	bad := map[string]string{
		"не JSON":                 `{`,
		"нет адреса":              `{"from":"a@b.ru","to":["c@d.ru"]}`,
		"нет отправителя":         `{"host":"smtp.corp","to":["c@d.ru"]}`,
		"нет получателей":         `{"host":"smtp.corp","from":"a@b.ru"}`,
		"пустой список":           `{"host":"smtp.corp","from":"a@b.ru","to":[]}`,
		"кривой получатель":       `{"host":"smtp.corp","from":"a@b.ru","to":["c@d.ru","не адрес"]}`,
		"кривой отправитель":      `{"host":"smtp.corp","from":"a b","to":["c@d.ru"]}`,
		"перевод строки в адресе": `{"host":"smtp.corp","from":"a@b.ru","to":["c@d.ru\r\nBcc: x@y.ru"]}`,
		"схема в адресе":          `{"host":"smtp://smtp.corp","from":"a@b.ru","to":["c@d.ru"]}`,
		"порт в адресе":           `{"host":"smtp.corp:25","from":"a@b.ru","to":["c@d.ru"]}`,
		"порт вне диапазона":      `{"host":"smtp.corp","port":70000,"from":"a@b.ru","to":["c@d.ru"]}`,
		"чужой режим TLS":         `{"host":"smtp.corp","tls":"ssl","from":"a@b.ru","to":["c@d.ru"]}`,
		"без проверки без TLS":    `{"host":"smtp.corp","tls":"none","tls_insecure":true,"from":"a@b.ru","to":["c@d.ru"]}`,
	}
	many := make([]string, maxRecipients+1)
	for i := range many {
		many[i] = fmt.Sprintf("u%d@corp.local", i)
	}
	tooMany, _ := json.Marshal(Config{Host: "smtp.corp", From: "a@b.ru", To: many})
	bad["больше 50 получателей"] = string(tooMany)

	for name, raw := range bad {
		if _, err := New(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: описание принято", name)
		}
	}

	good := []struct {
		raw, addr, tls string
		local          bool
	}{
		{`{"host":"smtp.corp","from":"Архикон <a@b.ru>","to":["c@d.ru"]}`, "smtp.corp:587", TLSStartTLS, false},
		{`{"host":"smtp.corp","tls":"tls","from":"a@b.ru","to":["c@d.ru"]}`, "smtp.corp:465", TLSImplicit, false},
		{`{"host":"smtp.corp","tls":"none","from":"a@b.ru","to":["c@d.ru"]}`, "smtp.corp:25", TLSNone, false},
		{`{"host":"::1","port":2525,"tls":"starttls","tls_insecure":true,"from":"a@b.ru","to":["c@d.ru"]}`, "[::1]:2525", TLSStartTLS, true},
		{`{"host":"localhost","tls":"none","from":"a@b.ru","to":["c@d.ru"]}`, "localhost:25", TLSNone, true},
	}
	for _, g := range good {
		p, err := New(json.RawMessage(g.raw))
		if err != nil {
			t.Fatalf("%s: %v", g.raw, err)
		}
		if p.addr != g.addr || p.cfg.TLS != g.tls || p.local != g.local {
			t.Fatalf("%s: разобрано как %q, tls %q, local %v", g.raw, p.addr, p.cfg.TLS, p.local)
		}
	}

	p, err := New(json.RawMessage(`{"host":"smtp.corp","from":"a@b.ru","to":["c@d.ru","C@D.ru","e@f.ru"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.to) != 2 {
		t.Fatalf("дубль получателя не схлопнут: %v", p.to)
	}

	m := p.Manifest()
	if m.PluginType != sdk.NotifierEmail || m.RichFormat || m.RateLimited {
		t.Fatalf("манифест: %+v", m)
	}
}

func testMessage() sdk.Message {
	return sdk.Message{
		ID:        "01JABCDEF",
		Class:     sdk.ClassOperational,
		Severity:  sdk.SeverityHigh,
		Subject:   "Копия не снялась: Бухгалтерия",
		BodyPlain: "База «Бухгалтерия» не выгрузилась.\nПричина: нет места.",
		Payload: map[string]string{
			sdk.PayloadType:     "BACKUP_FAILED",
			sdk.PayloadTitle:    "Копия не снялась",
			sdk.PayloadClass:    "операционный",
			sdk.PayloadSeverity: "важно",
			sdk.PayloadSource:   "Бухгалтерия",
			sdk.PayloadInstance: "SRV-1C",
			sdk.PayloadAt:       "2026-10-09T03:15:00+03:00",
		},
	}
}

func TestSendStartTLSInsecure(t *testing.T) {
	srv := startServer(t, &testServer{tlsCfg: selfSignedTLS(t), startTLS: true, mechs: "PLAIN LOGIN"})
	p := srv.plugin(t, `"tls":"starttls","tls_insecure":true`, "a@corp.local", "b@corp.local", "Дежурный <c@corp.local>")

	if err := p.Send(context.Background(), testMessage(), goodCreds); err != nil {
		t.Fatal(err)
	}
	got := srv.only(t)
	if !got.tls || got.authMech != "PLAIN" || got.authUser != testUser {
		t.Fatalf("сессия: tls %v, вход %q как %q", got.tls, got.authMech, got.authUser)
	}
	if got.from != "archikon@corp.local" {
		t.Fatalf("MAIL FROM: %q", got.from)
	}
	if strings.Join(got.rcpt, " ") != "a@corp.local b@corp.local c@corp.local" {
		t.Fatalf("RCPT: %v", got.rcpt)
	}
	checkLetter(t, got.data, "[Архикон] ВАЖНО: Копия не снялась: Бухгалтерия",
		"База «Бухгалтерия» не выгрузилась.", "инстанс: SRV-1C", "важность: важно")
}

func TestSendImplicitTLS(t *testing.T) {
	srv := startServer(t, &testServer{tlsCfg: selfSignedTLS(t), implicit: true, mechs: "PLAIN"})
	p := srv.plugin(t, `"tls":"tls","tls_insecure":true`, "a@corp.local")

	msg := testMessage()
	delete(msg.Payload, sdk.PayloadSeverity)
	if err := p.Send(context.Background(), msg, goodCreds); err != nil {
		t.Fatal(err)
	}
	got := srv.only(t)
	if !got.tls || got.authMech != "PLAIN" {
		t.Fatalf("сессия: tls %v, вход %q", got.tls, got.authMech)
	}
	checkLetter(t, got.data, "[Архикон] Копия не снялась: Бухгалтерия", "Причина: нет места.")
}

func TestSendAuthLoginFallback(t *testing.T) {
	srv := startServer(t, &testServer{tlsCfg: selfSignedTLS(t), startTLS: true, mechs: "LOGIN"})
	p := srv.plugin(t, `"tls_insecure":true`, "a@corp.local")

	if err := p.Send(context.Background(), testMessage(), goodCreds); err != nil {
		t.Fatal(err)
	}
	if got := srv.only(t); got.authMech != "LOGIN" || got.authUser != testUser {
		t.Fatalf("вход %q как %q", got.authMech, got.authUser)
	}
}

func TestWrongPasswordNotLeaked(t *testing.T) {
	for _, mechs := range []string{"PLAIN", "LOGIN"} {
		srv := startServer(t, &testServer{tlsCfg: selfSignedTLS(t), startTLS: true, mechs: mechs})
		p := srv.plugin(t, `"tls_insecure":true`, "a@corp.local")
		wrong, _ := json.Marshal(Credentials{User: testUser, Password: "не-тот-" + testPass})

		err := p.Send(context.Background(), testMessage(), wrong)
		if err == nil {
			t.Fatalf("%s: неверный пароль принят", mechs)
		}
		if strings.Contains(err.Error(), testPass) {
			t.Fatalf("%s: пароль в тексте ошибки: %v", mechs, err)
		}
		if !strings.Contains(err.Error(), "535") {
			t.Fatalf("%s: в ошибке нет ответа сервера: %v", mechs, err)
		}
		if n := len(srv.letters()); n != 0 {
			t.Fatalf("%s: письмо ушло без входа", mechs)
		}
	}
}

func TestNoAuthRelay(t *testing.T) {
	srv := startServer(t, &testServer{})
	p := srv.plugin(t, `"tls":"none"`, "a@corp.local")
	for _, creds := range [][]byte{nil, []byte(`{"user":"","password":""}`)} {
		if err := p.Send(context.Background(), testMessage(), creds); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range srv.letters() {
		if l.tls || l.authMech != "" {
			t.Fatalf("relay: tls %v, вход %q", l.tls, l.authMech)
		}
	}
}

func TestAuthWithoutTLS(t *testing.T) {
	// Не локальный сервер: отказ ещё до подключения.
	p, err := New(json.RawMessage(`{"host":"smtp.example.invalid","tls":"none","from":"a@b.ru","to":["c@d.ru"]}`))
	if err != nil {
		t.Fatal(err)
	}
	err = p.Send(context.Background(), testMessage(), goodCreds)
	if err == nil || !strings.Contains(err.Error(), "открытым текстом") {
		t.Fatalf("вход без TLS не отвергнут: %v", err)
	}
	if strings.Contains(err.Error(), testPass) {
		t.Fatalf("пароль в тексте ошибки: %v", err)
	}

	// Локальный — можно.
	srv := startServer(t, &testServer{mechs: "PLAIN"})
	lp := srv.plugin(t, `"tls":"none"`, "a@corp.local")
	if err := lp.Send(context.Background(), testMessage(), goodCreds); err != nil {
		t.Fatal(err)
	}
	if got := srv.only(t); got.tls || got.authUser != testUser {
		t.Fatalf("локально: tls %v, вход как %q", got.tls, got.authUser)
	}
}

func TestSelfSignedRejected(t *testing.T) {
	for _, mode := range []string{"starttls", "tls"} {
		srv := startServer(t, &testServer{tlsCfg: selfSignedTLS(t), startTLS: true, implicit: mode == "tls", mechs: "PLAIN"})
		p := srv.plugin(t, `"tls":"`+mode+`"`, "a@corp.local")
		err := p.Send(context.Background(), testMessage(), goodCreds)
		if err == nil {
			t.Fatalf("%s: самоподписанный сертификат принят без tls_insecure", mode)
		}
		if !strings.Contains(err.Error(), "самоподписанный") {
			t.Fatalf("%s: нет подсказки про сертификат: %v", mode, err)
		}
		if len(srv.letters()) != 0 {
			t.Fatalf("%s: письмо ушло", mode)
		}
	}
}

func TestStartTLSNotOffered(t *testing.T) {
	srv := startServer(t, &testServer{mechs: "PLAIN"})
	p := srv.plugin(t, `"tls":"starttls"`, "a@corp.local")
	err := p.Send(context.Background(), testMessage(), goodCreds)
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("сервер без STARTTLS: %v", err)
	}
	if len(srv.letters()) != 0 {
		t.Fatal("письмо ушло открытым текстом")
	}
}

func TestServerRejectsLetter(t *testing.T) {
	srv := startServer(t, &testServer{rejectData: "554 5.7.1 Message rejected as spam"})
	p := srv.plugin(t, `"tls":"none"`, "a@corp.local")
	err := p.Send(context.Background(), testMessage(), nil)
	if err == nil || !strings.Contains(err.Error(), "554") || !strings.Contains(err.Error(), "spam") {
		t.Fatalf("отказ сервера: %v", err)
	}
}

func TestHungServer(t *testing.T) {
	srv := startServer(t, &testServer{hang: true})
	p := srv.plugin(t, `"tls":"none"`, "a@corp.local")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := p.Send(ctx, testMessage(), nil)
	if err == nil {
		t.Fatal("зависший сервер: ошибки нет")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("зависший сервер держал %v", d)
	}

	// Отмена посреди разговора, а не по сроку.
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start = time.Now()
	if err := p.Send(ctx, testMessage(), nil); err == nil {
		t.Fatal("отмена: ошибки нет")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("отмена сработала через %v", d)
	}

	// Собственный срок плагина — без срока в контексте.
	old := sendTimeout
	sendTimeout = 300 * time.Millisecond
	defer func() { sendTimeout = old }()
	start = time.Now()
	if err := p.Send(context.Background(), testMessage(), nil); err == nil {
		t.Fatal("собственный срок: ошибки нет")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("собственный срок сработал через %v", d)
	}
}

func TestHeaderInjection(t *testing.T) {
	srv := startServer(t, &testServer{})
	p := srv.plugin(t, `"tls":"none"`, "a@corp.local")

	msg := testMessage()
	msg.Subject = "Тема\r\nBcc: evil@attacker.example\r\n\r\nподмена"
	msg.ID = "id\r\nX-Evil: 1"
	if err := p.Send(context.Background(), msg, nil); err != nil {
		t.Fatal(err)
	}
	got := srv.only(t)
	if strings.Join(got.rcpt, " ") != "a@corp.local" {
		t.Fatalf("RCPT: %v", got.rcpt)
	}
	m := checkLetter(t, got.data, "[Архикон] ВАЖНО: Тема Bcc: evil@attacker.example подмена", "не выгрузилась")
	if m.Header.Get("Bcc") != "" || m.Header.Get("X-Evil") != "" {
		t.Fatalf("заголовок внедрён: %v", m.Header)
	}
	if id := m.Header.Get("Message-ID"); id != "<idX-Evil1@archikon>" {
		t.Fatalf("Message-ID: %q", id)
	}
}

func TestLongSubjectFolded(t *testing.T) {
	p, err := New(json.RawMessage(`{"host":"smtp.corp","from":"a@b.ru","to":["c@d.ru"]}`))
	if err != nil {
		t.Fatal(err)
	}
	msg := testMessage()
	msg.Subject = strings.Repeat("Очень длинная тема ", 30)
	raw, err := p.compose(msg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > 998 {
			t.Fatalf("строка письма длиннее 998: %d", len(line))
		}
	}
	m, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	subj, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(subj, "[Архикон] ВАЖНО: Очень длинная тема Очень") || !strings.HasSuffix(subj, "…") {
		t.Fatalf("тема: %q", subj)
	}
}

// checkLetter разбирает письмо, сверяет тему и что в теле есть нужные строки.
func checkLetter(t *testing.T, data, subject string, body ...string) *mail.Message {
	t.Helper()
	m, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatalf("письмо не разбирается: %v\n%s", err, data)
	}
	subj, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if err != nil {
		t.Fatal(err)
	}
	if subj != subject {
		t.Fatalf("тема %q, ждали %q", subj, subject)
	}
	for _, h := range []string{"From", "To", "Date", "Message-ID", "MIME-Version"} {
		if m.Header.Get(h) == "" {
			t.Fatalf("нет заголовка %s", h)
		}
	}
	if _, err := m.Header.Date(); err != nil {
		t.Fatalf("Date: %v", err)
	}
	if _, err := m.Header.AddressList("To"); err != nil {
		t.Fatalf("To: %v", err)
	}
	if ct := m.Header.Get("Content-Type"); ct != "text/plain; charset=UTF-8" {
		t.Fatalf("Content-Type: %q", ct)
	}
	raw, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, m.Body))
	if err != nil {
		t.Fatalf("тело не base64: %v", err)
	}
	text := string(raw)
	for _, want := range body {
		if !strings.Contains(text, want) {
			t.Fatalf("в теле нет %q:\n%s", want, text)
		}
	}
	return m
}

func selfSignedTLS(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "archikon-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

// --- SMTP-сервер для тестов ---

// testServer — SMTP-сервер внутри теста: EHLO, STARTTLS, AUTH PLAIN/LOGIN,
// MAIL/RCPT/DATA/QUIT. Каждое соединение — своя горутина.
type testServer struct {
	tlsCfg     *tls.Config // не nil — сервер умеет TLS
	implicit   bool        // TLS с первого байта
	startTLS   bool        // объявлять STARTTLS
	mechs      string      // объявляемые способы входа: "PLAIN LOGIN"; пусто — без AUTH
	hang       bool        // принять соединение и молчать
	rejectData string      // ответ на конец DATA вместо 250

	ln   net.Listener
	wg   sync.WaitGroup
	mu   sync.Mutex
	got  []letter
	done chan struct{}
}

type letter struct {
	tls      bool
	authMech string
	authUser string
	from     string
	rcpt     []string
	data     string
}

func startServer(t *testing.T, s *testServer) *testServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.ln = ln
	s.done = make(chan struct{})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				s.serve(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		close(s.done)
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

// plugin — плагин на этот сервер; extra — дополнительные поля описания.
func (s *testServer) plugin(t *testing.T, extra string, to ...string) *Plugin {
	t.Helper()
	port := s.ln.Addr().(*net.TCPAddr).Port
	toJSON, _ := json.Marshal(to)
	raw := `{"host":"127.0.0.1","port":` + strconv.Itoa(port) +
		`,"from":"Архикон <archikon@corp.local>","to":` + string(toJSON)
	if extra != "" {
		raw += "," + extra
	}
	p, err := New(json.RawMessage(raw + "}"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (s *testServer) letters() []letter {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]letter(nil), s.got...)
}

func (s *testServer) only(t *testing.T) letter {
	t.Helper()
	got := s.letters()
	if len(got) != 1 {
		t.Fatalf("писем %d, ждали одно", len(got))
	}
	return got[0]
}

func (s *testServer) serve(conn net.Conn) {
	if s.hang {
		select {
		case <-s.done:
		case <-readUntilClosed(conn):
		}
		return
	}
	var cur letter
	if s.implicit {
		tc := tls.Server(conn, s.tlsCfg)
		if tc.Handshake() != nil {
			return
		}
		conn = tc
		cur.tls = true
	}
	tp := textproto.NewConn(conn)
	reply := func(format string, args ...any) bool {
		return tp.PrintfLine(format, args...) == nil
	}
	if !reply("220 test.local ESMTP") {
		return
	}
	authed := false
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO":
			lines := []string{"test.local"}
			if s.startTLS && !cur.tls {
				lines = append(lines, "STARTTLS")
			}
			if s.mechs != "" {
				lines = append(lines, "AUTH "+s.mechs)
			}
			lines = append(lines, "8BITMIME")
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				reply("250%s%s", sep, l)
			}
		case "HELO", "NOOP", "RSET":
			reply("250 OK")
		case "STARTTLS":
			if !s.startTLS || cur.tls {
				reply("502 not available")
				continue
			}
			reply("220 Ready to start TLS")
			tc := tls.Server(conn, s.tlsCfg)
			if tc.Handshake() != nil {
				return
			}
			conn = tc
			tp = textproto.NewConn(conn)
			cur.tls = true
		case "AUTH":
			mech, initial, _ := strings.Cut(arg, " ")
			mech = strings.ToUpper(mech)
			if !strings.Contains(" "+s.mechs+" ", " "+mech+" ") {
				reply("504 mechanism not supported")
				continue
			}
			var user, pass string
			switch mech {
			case "PLAIN":
				if initial == "" {
					reply("334 ")
					if initial, err = tp.ReadLine(); err != nil {
						return
					}
				}
				dec, _ := base64.StdEncoding.DecodeString(initial)
				parts := strings.Split(string(dec), "\x00")
				if len(parts) == 3 {
					user, pass = parts[1], parts[2]
				}
			case "LOGIN":
				reply("334 %s", base64.StdEncoding.EncodeToString([]byte("Username:")))
				u, err := tp.ReadLine()
				if err != nil {
					return
				}
				reply("334 %s", base64.StdEncoding.EncodeToString([]byte("Password:")))
				pw, err := tp.ReadLine()
				if err != nil {
					return
				}
				ub, _ := base64.StdEncoding.DecodeString(u)
				pb, _ := base64.StdEncoding.DecodeString(pw)
				user, pass = string(ub), string(pb)
			}
			if user != testUser || pass != testPass {
				reply("535 5.7.8 Authentication credentials invalid")
				continue
			}
			authed = true
			cur.authMech, cur.authUser = mech, user
			reply("235 2.7.0 Authentication successful")
		case "MAIL":
			if s.mechs != "" && !authed {
				reply("530 5.7.0 Authentication required")
				continue
			}
			cur.from = addrArg(arg)
			cur.rcpt = nil
			reply("250 OK")
		case "RCPT":
			cur.rcpt = append(cur.rcpt, addrArg(arg))
			reply("250 OK")
		case "DATA":
			reply("354 End data with <CR><LF>.<CR><LF>")
			data, err := io.ReadAll(tp.DotReader())
			if err != nil {
				return
			}
			if s.rejectData != "" {
				reply("%s", s.rejectData)
				continue
			}
			l := cur
			l.data = strings.ReplaceAll(string(data), "\n", "\r\n")
			s.mu.Lock()
			s.got = append(s.got, l)
			s.mu.Unlock()
			reply("250 OK queued")
		case "QUIT":
			reply("221 Bye")
			return
		default:
			reply("502 command not implemented")
		}
	}
}

// addrArg — адрес из «FROM:<a@b> BODY=8BITMIME».
func addrArg(arg string) string {
	i, j := strings.Index(arg, "<"), strings.Index(arg, ">")
	if i < 0 || j < i {
		return ""
	}
	return arg[i+1 : j]
}

func readUntilClosed(conn net.Conn) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		_, _ = io.Copy(io.Discard, bufio.NewReader(conn))
	}()
	return ch
}
