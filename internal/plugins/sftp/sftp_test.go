package sftp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pkgsftp "github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	testUser     = "archikon"
	testPassword = "верный-пароль"
	testBase     = "/backups/archikon"
)

// testServer — SSH+SFTP-сервер в процессе теста поверх файловой системы
// в памяти. Внешних серверов тесты не требуют.
type testServer struct {
	host        string
	port        int
	fingerprint string

	cfg      *ssh.ServerConfig
	handlers pkgsftp.Handlers
	active   atomic.Int32 // открытых SSH-соединений

	mu         sync.Mutex
	authorized ssh.PublicKey // ключ, с которым пускаем по publickey
}

// plainCmd прячет StatVFS обработчика в памяти: сервер честно отвечает
// «не поддерживается» на любой ОС (на Linux InMemHandler спросил бы statvfs
// у настоящей ФС машины).
type plainCmd struct{ pkgsftp.FileCmder }

// statvfsCmd — сервер, который statvfs умеет и отвечает заданным.
type statvfsCmd struct {
	pkgsftp.FileCmder
	st pkgsftp.StatVFS
}

func (c statvfsCmd) StatVFS(*pkgsftp.Request) (*pkgsftp.StatVFS, error) {
	st := c.st
	return &st, nil
}

func newServer(t *testing.T, statvfs *pkgsftp.StatVFS) *testServer {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}

	srv := &testServer{handlers: pkgsftp.InMemHandler()}
	if statvfs != nil {
		srv.handlers.FileCmd = statvfsCmd{FileCmder: srv.handlers.FileCmd, st: *statvfs}
	} else {
		srv.handlers.FileCmd = plainCmd{FileCmder: srv.handlers.FileCmd}
	}
	srv.cfg = &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == testUser && string(pw) == testPassword {
				return nil, nil
			}
			return nil, errors.New("неверный пароль")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			srv.mu.Lock()
			defer srv.mu.Unlock()
			if c.User() == testUser && srv.authorized != nil && bytes.Equal(key.Marshal(), srv.authorized.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("ключ не разрешён")
		},
	}
	srv.cfg.AddHostKey(hostSigner)
	srv.fingerprint = ssh.FingerprintSHA256(hostSigner.PublicKey())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	tcp := ln.Addr().(*net.TCPAddr)
	srv.host, srv.port = tcp.IP.String(), tcp.Port

	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.serveConn(nc)
		}
	}()
	return srv
}

func (s *testServer) serveConn(nc net.Conn) {
	s.active.Add(1)
	defer s.active.Add(-1)
	defer nc.Close()
	conn, chans, reqs, err := ssh.NewServerConn(nc, s.cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)
	for nch := range chans {
		if nch.ChannelType() != "session" {
			_ = nch.Reject(ssh.UnknownChannelType, "только session")
			continue
		}
		ch, chReqs, err := nch.Accept()
		if err != nil {
			continue
		}
		go s.serveSession(ch, chReqs)
	}
}

func (s *testServer) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
		_ = req.Reply(ok, nil)
		if !ok {
			continue
		}
		go func() {
			for r := range reqs {
				_ = r.Reply(false, nil)
			}
		}()
		rs := pkgsftp.NewRequestServer(ch, s.handlers)
		_ = rs.Serve()
		_ = rs.Close()
		return
	}
}

func (s *testServer) authorize(key ssh.PublicKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authorized = key
}

// waitIdle — все соединения плагина закрыты: ни один вызов не оставил
// висящего SSH-соединения.
func (s *testServer) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.active.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("открытых соединений осталось %d", s.active.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *testServer) plugin(t *testing.T, extra map[string]any) *Plugin {
	t.Helper()
	cfg := map[string]any{"host": s.host, "port": s.port, "path": testBase, "host_key": s.fingerprint}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	p, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func passwordCreds(pw string) []byte {
	raw, _ := json.Marshal(Credentials{User: testUser, Password: pw})
	return raw
}

var creds = passwordCreds(testPassword)

func put(t *testing.T, p *Plugin, key, body string) int64 {
	t.Helper()
	n, err := p.Put(context.Background(), key, strings.NewReader(body), creds)
	if err != nil {
		t.Fatalf("Put(%s): %v", key, err)
	}
	return n
}

func fetch(t *testing.T, p *Plugin, key string) string {
	t.Helper()
	r, err := p.Fetch(context.Background(), key, creds)
	if err != nil {
		t.Fatalf("Fetch(%s): %v", key, err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// serverFiles — все файлы под базовым каталогом, включая временные, глазами
// самого сервера (мимо List, который .part-файлы прячет).
func serverFiles(t *testing.T, p *Plugin) []string {
	t.Helper()
	s, err := p.connect(context.Background(), creds)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var out []string
	w := s.sftp.Walk(testBase)
	for w.Step() {
		if w.Err() != nil {
			if errors.Is(w.Err(), os.ErrNotExist) {
				return nil
			}
			t.Fatal(w.Err())
		}
		if !w.Stat().IsDir() {
			out = append(out, w.Path())
		}
	}
	return out
}

func serverExists(t *testing.T, p *Plugin, full string) bool {
	t.Helper()
	s, err := p.connect(context.Background(), creds)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	_, err = s.sftp.Stat(full)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func TestConfigValidation(t *testing.T) {
	bad := map[string]string{
		"нет адреса":         `{"path":"/b"}`,
		"нет пути":           `{"host":"sftp.example.ru"}`,
		"путь относительный": `{"host":"sftp.example.ru","path":"backups"}`,
		"путь windows":       `{"host":"sftp.example.ru","path":"C:\\backups"}`,
		"порт в адресе":      `{"host":"sftp.example.ru:2222","path":"/b"}`,
		"схема в адресе":     `{"host":"sftp://sftp.example.ru","path":"/b"}`,
		"порт вне диапазона": `{"host":"sftp.example.ru","port":70000,"path":"/b"}`,
		"отпечаток не тот":   `{"host":"sftp.example.ru","path":"/b","host_key":"MD5:16:27:ac:a5:76:28:2d:36:63:1b:56:4d:eb:df:a6:48"}`,
	}
	for name, raw := range bad {
		if _, err := New(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: описание принято", name)
		}
	}

	p, err := New(json.RawMessage(`{"host":"sftp.example.ru","path":"/backups/archikon/"}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.addr != "sftp.example.ru:22" || p.base != testBase || p.hostKey != "" {
		t.Fatalf("разобрано как %+v", p)
	}

	// Отпечаток с выравниванием и без префикса — тот же отпечаток.
	fp := ssh.FingerprintSHA256(newClientKey(t).PublicKey())
	raw, _ := json.Marshal(map[string]any{
		"host": "::1", "port": 2222, "path": "/b",
		"host_key": " " + strings.TrimPrefix(fp, "SHA256:") + "= ",
	})
	p, err = New(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p.hostKey != fp || p.addr != "[::1]:2222" {
		t.Fatalf("разобрано как %+v, ожидался отпечаток %s", p, fp)
	}
}

func TestManifestIsHonest(t *testing.T) {
	m := (&Plugin{}).Manifest()
	if m.PluginType != "sftp" || !m.SupportsStreaming || !m.SupportsRangeRead {
		t.Fatalf("манифест: %+v", m)
	}
	if m.IsImmutable {
		t.Fatal("SFTP объявлен immutable: ядро перестанет звать Delete и понадеется на WORM")
	}
}

func TestFetchHostKey(t *testing.T) {
	srv := newServer(t, nil)
	got, err := FetchHostKey(context.Background(), srv.host, srv.port)
	if err != nil {
		t.Fatal(err)
	}
	if got != srv.fingerprint {
		t.Fatalf("отпечаток %s, у сервера %s", got, srv.fingerprint)
	}
	srv.waitIdle(t)
}

// Без отпечатка плагин не подключается, но называет ключ сервера: оператору
// есть что сверить с администратором.
func TestUnknownHostKeyRefused(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, map[string]any{"host_key": ""})
	_, _, err := p.CheckQuota(context.Background(), creds)
	if !errors.Is(err, ErrHostKeyUnknown) {
		t.Fatalf("ожидался ErrHostKeyUnknown, получено %v", err)
	}
	if !strings.Contains(err.Error(), srv.fingerprint) {
		t.Fatalf("в ошибке нет отпечатка сервера %s: %v", srv.fingerprint, err)
	}
	srv.waitIdle(t)
}

func TestHostKeyMismatchRefused(t *testing.T) {
	srv := newServer(t, nil)
	other := ssh.FingerprintSHA256(newClientKey(t).PublicKey())
	p := srv.plugin(t, map[string]any{"host_key": other})
	_, err := p.Put(context.Background(), "a.bin", strings.NewReader("x"), creds)
	if !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("ожидался ErrHostKeyMismatch, получено %v", err)
	}
	if !strings.Contains(err.Error(), srv.fingerprint) || !strings.Contains(err.Error(), other) {
		t.Fatalf("в ошибке нет обоих отпечатков: %v", err)
	}
	if strings.Contains(err.Error(), testPassword) {
		t.Fatal("пароль попал в ошибку")
	}
}

func TestWrongPasswordRefused(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	_, _, err := p.CheckQuota(context.Background(), passwordCreds("неверный-пароль"))
	if err == nil {
		t.Fatal("вход с неверным паролем удался")
	}
	if errors.Is(err, ErrHostKeyUnknown) || errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("ошибка входа выдана за ошибку ключа сервера: %v", err)
	}
	if strings.Contains(err.Error(), "неверный-пароль") {
		t.Fatalf("пароль попал в ошибку: %v", err)
	}
	// Оператору — что не так, а не только «ssh: unable to authenticate» (v1.21).
	if !strings.Contains(err.Error(), "сервер не принял") {
		t.Fatalf("отказ входа без подсказки: %v", err)
	}
	srv.waitIdle(t)
}

func TestNoCredsIsClearError(t *testing.T) {
	p, _ := New(json.RawMessage(`{"host":"127.0.0.1","port":1,"path":"/b"}`))
	for _, raw := range []string{"", `{"user":""}`, `{"user":"u"}`} {
		if _, err := p.Put(context.Background(), "k", strings.NewReader("x"), []byte(raw)); !errors.Is(err, ErrNoCreds) {
			t.Fatalf("учётные данные %q: %v", raw, err)
		}
	}
	const secret = "очень-секретный-пароль"
	_, err := p.Put(context.Background(), "k", strings.NewReader("x"), []byte(`{"user":"u","password":"`+secret))
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("кривые учётные данные: %v", err)
	}
}

func TestPutFetchRoundTrip(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/Бухгалтерия_20260714_0300_a1b2.bin"

	// Больше пакета SFTP и буфера чтения: проверяем параллельную запись и чтение.
	payload := make([]byte, 3<<20+12345)
	_, _ = rand.Read(payload)
	n, err := p.Put(context.Background(), key, io.MultiReader(bytes.NewReader(payload)), creds)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("записано %d из %d", n, len(payload))
	}

	// Чтение и через Read маленькими кусками, и через io.Copy (WriteTo).
	r, err := p.Fetch(context.Background(), key, creds)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	buf := make([]byte, 1000)
	for {
		m, err := r.Read(buf)
		got.Write(buf[:m])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	_ = r.Close()
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatal("прочитано не то, что записано (Read)")
	}

	r, err = p.Fetch(context.Background(), key, creds)
	if err != nil {
		t.Fatal(err)
	}
	got.Reset()
	if _, err := io.Copy(&got, r); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatal("прочитано не то, что записано (io.Copy)")
	}

	// Временный файл не остался ни в списке, ни на сервере.
	if files := serverFiles(t, p); len(files) != 1 || files[0] != testBase+"/"+key {
		t.Fatalf("на сервере %v", files)
	}
	srv.waitIdle(t)
}

// Перезапись запрещена (naming §4): под существующим ключом может лежать
// чужая живая точка.
func TestPutRefusesOverwrite(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/a.bin"
	put(t, p, key, "первая")

	_, err := p.Put(context.Background(), key, strings.NewReader("вторая"), creds)
	if !errors.Is(err, ErrExists) {
		t.Fatalf("ожидался ErrExists, получено %v", err)
	}
	if got := fetch(t, p, key); got != "первая" {
		t.Fatalf("артефакт затёрт: %q", got)
	}
	if files := serverFiles(t, p); len(files) != 1 {
		t.Fatalf("на сервере %v", files)
	}
}

// Оборванная заливка не должна оставить ни обрубок под настоящим ключом, ни
// временный файл.
func TestPutLeavesNothingOnFailure(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/broken.bin"

	if _, err := p.Put(context.Background(), key, &failingReader{after: 100 << 10}, creds); err == nil {
		t.Fatal("Put с обрывом завершился успешно")
	}
	if _, err := p.Fetch(context.Background(), key, creds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("под ключом оказался обрубок: %v", err)
	}
	if files := serverFiles(t, p); len(files) != 0 {
		t.Fatalf("после обрыва на сервере остались %v", files)
	}
	srv.waitIdle(t)
}

func TestPutHonoursContextCancel(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Put(ctx, "sources/src-1/a.bin", strings.NewReader("данные"), creds); !errors.Is(err, context.Canceled) {
		t.Fatalf("ожидалась отмена контекста, получено %v", err)
	}

	// Отмена посреди заливки: соединение рвётся, а временный файл всё равно
	// убирается.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	r := &cancellingReader{cancelAfter: 200 << 10, cancel: cancel}
	if _, err := p.Put(ctx, "sources/src-1/b.bin", r, creds); !errors.Is(err, context.Canceled) {
		t.Fatalf("ожидалась отмена контекста, получено %v", err)
	}
	if files := serverFiles(t, p); len(files) != 0 {
		t.Fatalf("после отмены на сервере остались %v", files)
	}
	srv.waitIdle(t)
}

func TestFetchRange(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/a.bin"
	put(t, p, key, "0123456789")

	for _, tc := range []struct {
		off, n int64
		want   string
	}{{3, 4, "3456"}, {0, 1, "0"}, {8, 10, "89"}} {
		r, err := p.FetchRange(context.Background(), key, tc.off, tc.n, creds)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil || string(got) != tc.want {
			t.Fatalf("кусок %d+%d = %q (%v), ожидался %q", tc.off, tc.n, got, err, tc.want)
		}
	}
	for _, bad := range [][2]int64{{-1, 4}, {0, 0}, {0, -1}} {
		if _, err := p.FetchRange(context.Background(), key, bad[0], bad[1], creds); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("диапазон %v принят: %v", bad, err)
		}
	}
	if _, err := p.FetchRange(context.Background(), "sources/нет.bin", 0, 1, creds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("диапазон отсутствующего ключа: %v", err)
	}
	srv.waitIdle(t)
}

func TestFetchMissingIsNotFound(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	if _, err := p.Fetch(context.Background(), "sources/src-1/нет.bin", creds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ожидался ErrNotFound, получено %v", err)
	}
	srv.waitIdle(t)
}

func TestListByPrefix(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	ctx := context.Background()

	if keys, err := p.List(ctx, "", creds); err != nil || len(keys) != 0 {
		t.Fatalf("список до первой записи: %v %v", keys, err)
	}
	for _, k := range []string{
		"sources/src-2/b.bin",
		"sources/src-1/a.meta.yml",
		"sources/src-10/c.bin",
		"sources/src-1/a.bin",
		"self/20260714T030012Z.selfbackup",
	} {
		put(t, p, k, k)
	}

	cases := map[string][]string{
		"sources/src-1/": {"sources/src-1/a.bin", "sources/src-1/a.meta.yml"},
		// Префикс — строка, а не каталог.
		"sources/src-1":     {"sources/src-1/a.bin", "sources/src-1/a.meta.yml", "sources/src-10/c.bin"},
		"sources/src-1/a.m": {"sources/src-1/a.meta.yml"},
		"s": {
			"self/20260714T030012Z.selfbackup",
			"sources/src-1/a.bin", "sources/src-1/a.meta.yml", "sources/src-10/c.bin", "sources/src-2/b.bin",
		},
		"":                 nil, // проверяется отдельно: все пять
		"sources/zzz/q":    {},
		"нет/":             {},
		"../":              {},
		"sources//src-1/":  {},
		"sources/src-2/b.": {"sources/src-2/b.bin"},
	}
	for prefix, want := range cases {
		got, err := p.List(ctx, prefix, creds)
		if err != nil {
			t.Fatalf("List(%q): %v", prefix, err)
		}
		if prefix == "" {
			if len(got) != 5 {
				t.Fatalf("List(\"\") = %v", got)
			}
			continue
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("List(%q) = %v, ожидалось %v", prefix, got, want)
		}
	}
	srv.waitIdle(t)
}

func TestDeleteIsIdempotentAndPrunesDirs(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	ctx := context.Background()
	put(t, p, "sources/src-1/a.bin", "a")
	put(t, p, "sources/src-2/deep/b.bin", "b")

	for range 2 {
		if err := p.Delete(ctx, "sources/src-2/deep/b.bin", creds); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if _, err := p.Fetch(ctx, "sources/src-2/deep/b.bin", creds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("артефакт пережил удаление: %v", err)
	}
	if serverExists(t, p, testBase+"/sources/src-2") {
		t.Fatal("опустевший каталог источника не подчищен")
	}
	if !serverExists(t, p, testBase+"/sources/src-1/a.bin") {
		t.Fatal("удаление задело соседа")
	}

	if err := p.Delete(ctx, "sources/src-1/a.bin", creds); err != nil {
		t.Fatal(err)
	}
	if serverExists(t, p, testBase+"/sources") {
		t.Fatal("опустевший каталог sources не подчищен")
	}
	if !serverExists(t, p, testBase) {
		t.Fatal("подчистка снесла базовый каталог назначения")
	}
	srv.waitIdle(t)
}

func TestCheckIntegrityIsShallow(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	ctx := context.Background()
	const key = "sources/src-1/a.bin"
	const body = "данные"
	put(t, p, key, body)

	if ok, err := p.CheckIntegrity(ctx, key, int64(len(body)), creds); err != nil || !ok {
		t.Fatalf("целостность = %v (%v), ожидалось true", ok, err)
	}
	if ok, err := p.CheckIntegrity(ctx, key, int64(len(body))+1, creds); err != nil || ok {
		t.Fatalf("размер разошёлся, но проверка = %v (%v)", ok, err)
	}
	// Пропавший артефакт — не ошибка вызова, а честное «нет».
	if ok, err := p.CheckIntegrity(ctx, "sources/src-1/нет.bin", 1, creds); err != nil || ok {
		t.Fatalf("для отсутствующего ключа получено %v (%v)", ok, err)
	}
	srv.waitIdle(t)
}

func TestCheckQuotaWithQuota(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, map[string]any{"quota_bytes": 1000})
	ctx := context.Background()
	put(t, p, "sources/src-1/a.bin", strings.Repeat("a", 200))
	put(t, p, "sources/src-2/b.bin", strings.Repeat("b", 100))

	free, total, err := p.CheckQuota(ctx, creds)
	if err != nil {
		t.Fatal(err)
	}
	if free != 700 || total != 1000 {
		t.Fatalf("место: свободно %d из %d, ожидалось 700 из 1000", free, total)
	}

	put(t, p, "sources/src-3/c.bin", strings.Repeat("c", 900))
	if free, _, err := p.CheckQuota(ctx, creds); err != nil || free != 0 {
		t.Fatalf("сверх квоты: свободно %d (%v), ожидалось 0", free, err)
	}
	srv.waitIdle(t)
}

// Сервер не умеет statvfs и квоты нет — место неограниченно, но доступ
// проверен, а базовый каталог заведён.
func TestCheckQuotaUnlimitedWithoutStatVFS(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	free, total, err := p.CheckQuota(context.Background(), creds)
	if err != nil {
		t.Fatal(err)
	}
	if free != math.MaxInt64 || total != 0 {
		t.Fatalf("место: свободно %d из %d, ожидалось «неограниченно»", free, total)
	}
	if !serverExists(t, p, testBase) {
		t.Fatal("базовый каталог не заведён")
	}
	srv.waitIdle(t)
}

func TestCheckQuotaFromStatVFS(t *testing.T) {
	srv := newServer(t, &pkgsftp.StatVFS{Bsize: 4096, Frsize: 4096, Blocks: 1000, Bfree: 300, Bavail: 250})
	p := srv.plugin(t, nil)
	free, total, err := p.CheckQuota(context.Background(), creds)
	if err != nil {
		t.Fatal(err)
	}
	if free != 250*4096 || total != 1000*4096 {
		t.Fatalf("место: свободно %d из %d", free, total)
	}
	srv.waitIdle(t)
}

// Ключ не нормализуется, а отвергается — и до похода в сеть.
func TestNonCanonicalKeysRejected(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	ctx := context.Background()
	for _, key := range []string{"", "/abs", "a/../b", "../x", "..", "a//b", `a\b`, "a/./b", "a/", "a\x00b"} {
		if _, err := p.Put(ctx, key, strings.NewReader("x"), creds); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Put: ключ %q принят: %v", key, err)
		}
		if _, err := p.Fetch(ctx, key, creds); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Fetch: ключ %q принят: %v", key, err)
		}
		if err := p.Delete(ctx, key, creds); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Delete: ключ %q принят: %v", key, err)
		}
		if _, err := p.CheckIntegrity(ctx, key, 1, creds); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("CheckIntegrity: ключ %q принят: %v", key, err)
		}
	}
	if srv.active.Load() != 0 {
		t.Fatal("с недопустимым ключом плагин ходил на сервер")
	}
	if files := serverFiles(t, p); len(files) != 0 {
		t.Fatalf("на сервере %v", files)
	}
}

func TestPublicKeyAuth(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	ctx := context.Background()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	srv.authorize(pub)

	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyCreds, _ := json.Marshal(Credentials{User: testUser, PrivateKey: string(pem.EncodeToMemory(block))})
	if _, _, err := p.CheckQuota(ctx, keyCreds); err != nil {
		t.Fatalf("вход по ключу: %v", err)
	}

	// Зашифрованный ключ: с паролем ключа пускает, без него и с чужим —
	// внятный отказ без содержимого ключа.
	const passphrase = "пароль-ключа"
	block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	encPEM := string(pem.EncodeToMemory(block))
	encCreds, _ := json.Marshal(Credentials{User: testUser, PrivateKey: encPEM, Passphrase: passphrase})
	if _, _, err := p.CheckQuota(ctx, encCreds); err != nil {
		t.Fatalf("вход по зашифрованному ключу: %v", err)
	}
	for _, pp := range []string{"", "чужой"} {
		raw, _ := json.Marshal(Credentials{User: testUser, PrivateKey: encPEM, Passphrase: pp})
		_, _, err := p.CheckQuota(ctx, raw)
		if err == nil {
			t.Fatalf("пароль ключа %q: вход удался", pp)
		}
		if strings.Contains(err.Error(), "PRIVATE KEY") || (pp != "" && strings.Contains(err.Error(), pp)) {
			t.Fatalf("секрет попал в ошибку: %v", err)
		}
	}

	// Неразрешённый ключ — отказ.
	srv.authorize(newClientKey(t).PublicKey())
	if _, _, err := p.CheckQuota(ctx, keyCreds); err == nil {
		t.Fatal("вход по неразрешённому ключу удался")
	}
	srv.waitIdle(t)
}

func TestFetchHostKeyUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if _, err := FetchHostKey(context.Background(), "127.0.0.1", port); err == nil {
		t.Fatal("отпечаток получен с закрытого порта " + strconv.Itoa(port))
	}
}

func newClientKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type failingReader struct{ after int }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.after <= 0 {
		return 0, errors.New("обрыв источника")
	}
	n := min(len(p), f.after)
	for i := range n {
		p[i] = 'x'
	}
	f.after -= n
	return n, nil
}

// cancellingReader отдаёт данные без конца и отменяет контекст, отдав
// cancelAfter байт, — как остановка задачи посреди заливки.
type cancellingReader struct {
	cancelAfter int
	cancel      context.CancelFunc
}

func (c *cancellingReader) Read(p []byte) (int, error) {
	if c.cancelAfter <= 0 {
		c.cancel()
	}
	n := min(len(p), max(c.cancelAfter, 1))
	for i := range n {
		p[i] = 'y'
	}
	c.cancelAfter -= n
	return n, nil
}

// Недописанное упавшим процессом убирается под префиксом; готовые ключи и
// чужие каталоги не трогаются (v1.22).
func TestSweepPartials(t *testing.T) {
	srv := newServer(t, nil)
	p := srv.plugin(t, nil)
	ctx := context.Background()
	put(t, p, "sources/src-1/a.bin", "готово")
	partials := []string{"sources/src-1/a.bin.part-0123456789abcdef", "sources/src-2/b.bin.part-0123456789abcdef"}
	s, err := p.connect(ctx, creds)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range partials {
		full := path.Join(p.base, rel)
		if err := s.sftp.MkdirAll(path.Dir(full)); err != nil {
			t.Fatal(err)
		}
		f, err := s.sftp.Create(full)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte("обрубок"))
		_ = f.Close()
	}
	s.close()

	n, err := p.SweepPartials(ctx, "sources/src-1/", creds)
	if err != nil || n != 1 {
		t.Fatalf("убрано %d, ошибка %v; ожидался 1", n, err)
	}
	s, err = p.connect(ctx, creds)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if _, err := s.sftp.Stat(path.Join(p.base, partials[0])); err == nil {
		t.Fatal("недописанный под префиксом остался")
	}
	if _, err := s.sftp.Stat(path.Join(p.base, partials[1])); err != nil {
		t.Fatal("тронут недописанный другой базы")
	}
	if got := fetch(t, p, "sources/src-1/a.bin"); got != "готово" {
		t.Fatal("тронут готовый артефакт")
	}
}
