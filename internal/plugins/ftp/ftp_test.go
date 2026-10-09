package ftp

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/big"
	"net"
	"net/textproto"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/naming"
)

const (
	testUser = "archikon"
	testPass = "пароль-1"
	testBase = "/backups/archikon"
)

var goodCreds, _ = json.Marshal(Credentials{User: testUser, Password: testPass})

func TestConfigValidation(t *testing.T) {
	bad := map[string]string{
		"не JSON":              `{`,
		"нет адреса":           `{"path":"/b"}`,
		"нет пути":             `{"host":"nas.local"}`,
		"путь относительный":   `{"host":"nas.local","path":"backups"}`,
		"путь наружу":          `{"host":"nas.local","path":"/a/../b"}`,
		"схема в адресе":       `{"host":"ftp://nas.local","path":"/b"}`,
		"порт в адресе":        `{"host":"nas.local:21","path":"/b"}`,
		"порт вне диапазона":   `{"host":"nas.local","port":70000,"path":"/b"}`,
		"чужой режим TLS":      `{"host":"nas.local","path":"/b","tls":"ssl"}`,
		"без проверки без TLS": `{"host":"nas.local","path":"/b","tls_insecure":true}`,
		"квота отрицательная":  `{"host":"nas.local","path":"/b","quota_bytes":-1}`,
	}
	for name, raw := range bad {
		if _, err := New(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: описание принято", name)
		}
	}

	good := []struct {
		raw, addr, base string
	}{
		{`{"host":"nas.local","path":"/backups/archikon/"}`, "nas.local:21", "/backups/archikon"},
		{`{"host":"nas.local","path":"/b","tls":"implicit"}`, "nas.local:990", "/b"},
		{`{"host":"nas.local","port":2121,"path":"/b","tls":"explicit","tls_insecure":true}`, "nas.local:2121", "/b"},
		{`{"host":"::1","path":"/"}`, "[::1]:21", "/"},
	}
	for _, g := range good {
		p, err := New(json.RawMessage(g.raw))
		if err != nil {
			t.Fatalf("%s: %v", g.raw, err)
		}
		if p.addr != g.addr || p.base != g.base {
			t.Fatalf("%s: разобрано как адрес %q, каталог %q", g.raw, p.addr, p.base)
		}
	}
}

// Ключ не нормализуется, а отвергается: переписав его молча, плагин положил
// бы артефакт не туда, где его записал в каталоге ядро.
func TestNonCanonicalKeysRejected(t *testing.T) {
	p := offlinePlugin(t)
	for _, key := range []string{
		"", "/abs", "a/../b", "../x", "..", ".", "a//b", `a\b`, "a/./b", "a/",
		"a\nb", "a\x00b", "x.bin.part-0123456789abcdef",
	} {
		if _, err := p.remotePath(key); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("ключ %q принят", key)
		}
		// И до сети дело не доходит: сервера по этому адресу нет.
		if _, err := p.Put(context.Background(), key, strings.NewReader("x"), goodCreds); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Put(%q): %v", key, err)
		}
	}
	for key, want := range map[string]string{
		"sources/src-1/point.bin": testBase + "/sources/src-1/point.bin",
		"x.part-1":                testBase + "/x.part-1",
	} {
		if got, err := p.remotePath(key); err != nil || got != want {
			t.Fatalf("канонический ключ %q: %q %v", key, got, err)
		}
	}
}

func TestNoCredsIsClearError(t *testing.T) {
	p := offlinePlugin(t)
	ctx := context.Background()
	for _, creds := range [][]byte{nil, []byte(`{"user":"","password":"x"}`)} {
		if _, err := p.Put(ctx, "k", strings.NewReader("x"), creds); !errors.Is(err, ErrNoCreds) {
			t.Fatalf("заливка без логина: %v", err)
		}
	}
	_, err := p.Put(ctx, "k", strings.NewReader("x"), []byte(`{"user":"u","password":"секрет`))
	if err == nil || strings.Contains(err.Error(), "секрет") {
		t.Fatalf("битые креды: %v", err)
	}
}

func TestWrongPasswordRefused(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	wrong, _ := json.Marshal(Credentials{User: testUser, Password: "не-тот-пароль"})

	_, _, err := p.CheckQuota(context.Background(), wrong)
	if err == nil || !strings.Contains(err.Error(), "530") {
		t.Fatalf("неверный пароль: %v", err)
	}
	if strings.Contains(err.Error(), "не-тот-пароль") {
		t.Fatalf("пароль утёк в ошибку: %v", err)
	}
	if _, err := p.Put(context.Background(), "a.bin", strings.NewReader("x"), wrong); err == nil {
		t.Fatal("заливка с неверным паролем прошла")
	}
	if files := srv.files(t); len(files) != 0 {
		t.Fatalf("без входа на сервере появились файлы: %v", files)
	}
}

func TestUnreachableServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	raw, _ := json.Marshal(map[string]any{"host": "127.0.0.1", "port": port, "path": testBase})
	p, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.CheckQuota(context.Background(), goodCreds); err == nil {
		t.Fatal("недоступный сервер прошёл проверку доступа")
	}
}

func TestPutFetchRoundTrip(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/Бухгалтерия_20260714_0300_a1b2.bin"
	payload := randomBytes(t, 1<<20+123)

	n, err := p.Put(context.Background(), key, bytes.NewReader(payload), goodCreds)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("записано %d байт, ожидалось %d", n, len(payload))
	}
	if got := fetch(t, p, key); !bytes.Equal([]byte(got), payload) {
		t.Fatal("прочитано не то, что записано")
	}
	want := []string{"backups/archikon/" + key}
	if files := srv.files(t); !equal(files, want) {
		t.Fatalf("на сервере %v, ожидалось %v (временный файл не убран?)", files, want)
	}

	// Пустой артефакт — тоже артефакт.
	if n := put(t, p, "sources/src-1/empty.bin", ""); n != 0 {
		t.Fatalf("пустой: записано %d", n)
	}
	if got := fetch(t, p, "sources/src-1/empty.bin"); got != "" {
		t.Fatalf("пустой прочитан как %q", got)
	}
}

// Перезапись запрещена (naming §4): под существующим ключом может лежать
// чужая живая точка.
func TestPutRefusesOverwrite(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/a.bin"
	put(t, p, key, "первая")

	_, err := p.Put(context.Background(), key, strings.NewReader("вторая"), goodCreds)
	if !errors.Is(err, ErrExists) {
		t.Fatalf("ожидался ErrExists, получено %v", err)
	}
	if got := fetch(t, p, key); got != "первая" {
		t.Fatalf("артефакт затёрт: %q", got)
	}
	if files := srv.files(t); len(files) != 1 {
		t.Fatalf("на сервере лишнее: %v", files)
	}
}

// Оборванная заливка не должна оставить обрубок — ни под настоящим ключом,
// ни во временном файле.
func TestPutLeavesNoArtifactOnFailure(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/broken.bin"

	if _, err := p.Put(context.Background(), key, &failingReader{after: 100 << 10}, goodCreds); err == nil {
		t.Fatal("Put с обрывом завершился успешно")
	}
	if _, err := p.Fetch(context.Background(), key, goodCreds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("под ключом оказался обрубок: %v", err)
	}
	if files := srv.files(t); len(files) != 0 {
		t.Fatalf("после обрыва на сервере остались %v", files)
	}
}

func TestPutHonoursContextCancel(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Put(ctx, "sources/src-1/a.bin", strings.NewReader("данные"), goodCreds); !errors.Is(err, context.Canceled) {
		t.Fatalf("ожидалась отмена контекста, получено %v", err)
	}

	// Отмена посреди заливки: поток останавливается, временный файл убран.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	_, err := p.Put(ctx, "sources/src-1/b.bin", &cancellingReader{cancel: cancel}, goodCreds)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("отмена посреди заливки: %v", err)
	}
	if files := srv.files(t); len(files) != 0 {
		t.Fatalf("после отмены на сервере остались %v", files)
	}
}

func TestFetchMissing(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	if _, err := p.Fetch(context.Background(), "sources/src-1/нет.bin", goodCreds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("отсутствующий ключ: %v", err)
	}
	if _, err := p.FetchRange(context.Background(), "sources/src-1/нет.bin", 0, 1, goodCreds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("отсутствующий ключ, диапазон: %v", err)
	}
}

func TestFetchRange(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/a.bin"
	put(t, p, key, "0123456789")

	for _, c := range []struct {
		offset, length int64
		want           string
	}{
		{3, 4, "3456"},
		{0, 10, "0123456789"},
		{8, 100, "89"},
		{10, 5, ""},
		{20, 1, ""},
	} {
		if got := fetchRange(t, p, key, c.offset, c.length); got != c.want {
			t.Fatalf("кусок %d+%d = %q, ожидалось %q", c.offset, c.length, got, c.want)
		}
	}
	for _, c := range [][2]int64{{-1, 1}, {0, 0}, {0, -1}} {
		if _, err := p.FetchRange(context.Background(), key, c[0], c[1], goodCreds); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("диапазон %d+%d принят: %v", c[0], c[1], err)
		}
	}
}

// Чтение, брошенное на середине, закрывается сразу и не мешает следующим
// вызовам.
func TestFetchClosedEarly(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/big.bin"
	payload := randomBytes(t, 4<<20)
	if _, err := p.Put(context.Background(), key, bytes.NewReader(payload), goodCreds); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	for _, open := range []func() (io.ReadCloser, error){
		func() (io.ReadCloser, error) { return p.Fetch(context.Background(), key, goodCreds) },
		func() (io.ReadCloser, error) {
			return p.FetchRange(context.Background(), key, 1000, 3<<20, goodCreds)
		},
	} {
		r, err := open()
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 10)
		if _, err := io.ReadFull(r, buf); err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatalf("закрытие брошенного чтения: %v", err)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("брошенное чтение закрывалось %s", d)
	}
	if got := fetchRange(t, p, key, 4<<20-5, 5); got != string(payload[4<<20-5:]) {
		t.Fatal("после брошенного чтения диапазон прочитан неверно")
	}
	if err := p.Delete(context.Background(), key, goodCreds); err != nil {
		t.Fatal(err)
	}
}

func TestListByPrefix(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	for _, key := range []string{
		"sources/src-2/b.bin",
		"sources/src-1/a.meta.yml",
		"sources/src-10/c.bin",
		"sources/src-1/a.bin",
		naming.SelfPrefix + "20260714T030012Z.selfbackup",
	} {
		put(t, p, key, "x")
	}
	// Обрубок чужой оборванной заливки: для ядра его не существует.
	srv.writeFile(t, testBase+"/sources/src-1/z.bin.part-0123456789abcdef", "обрубок")

	for prefix, want := range map[string][]string{
		"": {
			naming.SelfPrefix + "20260714T030012Z.selfbackup",
			"sources/src-1/a.bin", "sources/src-1/a.meta.yml",
			"sources/src-10/c.bin", "sources/src-2/b.bin",
		},
		"sources/src-1/":    {"sources/src-1/a.bin", "sources/src-1/a.meta.yml"},
		"sources/src-1":     {"sources/src-1/a.bin", "sources/src-1/a.meta.yml", "sources/src-10/c.bin"},
		"sources/src-1/a.":  {"sources/src-1/a.bin", "sources/src-1/a.meta.yml"},
		"sources/src-1/a.m": {"sources/src-1/a.meta.yml"},
		"sources/s":         {"sources/src-1/a.bin", "sources/src-1/a.meta.yml", "sources/src-10/c.bin", "sources/src-2/b.bin"},
		naming.SelfPrefix:   {naming.SelfPrefix + "20260714T030012Z.selfbackup"},
		"sources/src-3/":    nil,
		"nope":              nil,
		"../":               nil,
		"/sources/":         nil,
	} {
		got, err := p.List(context.Background(), prefix, goodCreds)
		if err != nil {
			t.Fatalf("List(%q): %v", prefix, err)
		}
		if !equal(got, want) {
			t.Fatalf("List(%q) = %v, ожидалось %v", prefix, got, want)
		}
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	ctx := context.Background()
	put(t, p, "sources/src-1/a.bin", "данные")
	put(t, p, "sources/src-2/b.bin", "данные")

	for range 2 {
		if err := p.Delete(ctx, "sources/src-1/a.bin", goodCreds); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if _, err := p.Fetch(ctx, "sources/src-1/a.bin", goodCreds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("артефакт пережил удаление: %v", err)
	}
	// Опустевший каталог источника убран, соседний и базовый — на месте.
	if srv.isDir(testBase + "/sources/src-1") {
		t.Fatal("опустевший каталог источника не убран")
	}
	if !srv.isDir(testBase + "/sources/src-2") {
		t.Fatal("убран непустой каталог")
	}
	if err := p.Delete(ctx, "sources/src-2/b.bin", goodCreds); err != nil {
		t.Fatal(err)
	}
	if srv.isDir(testBase+"/sources") || !srv.isDir(testBase) {
		t.Fatal("подчистка каталогов: убрано не то")
	}
}

func TestCheckIntegrityIsShallow(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/a.bin"
	const body = "данные"
	put(t, p, key, body)
	ctx := context.Background()

	if ok, err := p.CheckIntegrity(ctx, key, int64(len(body)), goodCreds); err != nil || !ok {
		t.Fatalf("целостность = %v (%v), ожидалось true", ok, err)
	}
	if ok, err := p.CheckIntegrity(ctx, key, int64(len(body))+1, goodCreds); err != nil || ok {
		t.Fatalf("размер разошёлся, но проверка = %v (%v)", ok, err)
	}
	// Пропавший артефакт — не ошибка вызова, а честное «нет».
	if ok, err := p.CheckIntegrity(ctx, "sources/src-1/нет.bin", 1, goodCreds); err != nil || ok {
		t.Fatalf("для отсутствующего ключа получено %v (%v)", ok, err)
	}
}

func TestCheckQuota(t *testing.T) {
	srv := startServer(t)
	ctx := context.Background()

	// Без квоты место неизвестно — для pre-flight неограниченно; базовый
	// каталог заведён: это и есть проверка доступа.
	free, total, err := srv.plugin(t, nil).CheckQuota(ctx, goodCreds)
	if err != nil {
		t.Fatal(err)
	}
	if free != math.MaxInt64 || total != 0 {
		t.Fatalf("без квоты: свободно %d из %d", free, total)
	}
	if !srv.isDir(testBase) {
		t.Fatal("базовый каталог не заведён")
	}

	p := srv.plugin(t, map[string]any{"quota_bytes": 1000})
	put(t, p, "sources/src-1/a.bin", strings.Repeat("a", 100))
	put(t, p, "sources/src-2/b.bin", strings.Repeat("b", 200))
	// Обрубок оборванной заливки место тоже занимает.
	srv.writeFile(t, testBase+"/sources/src-1/c.bin.part-0123456789abcdef", strings.Repeat("c", 50))
	free, total, err = p.CheckQuota(ctx, goodCreds)
	if err != nil {
		t.Fatal(err)
	}
	if free != 650 || total != 1000 {
		t.Fatalf("с квотой: свободно %d из %d, ожидалось 650 из 1000", free, total)
	}

	free, total, err = srv.plugin(t, map[string]any{"quota_bytes": 100}).CheckQuota(ctx, goodCreds)
	if err != nil || free != 0 || total != 100 {
		t.Fatalf("квота превышена: свободно %d из %d (%v), ожидалось 0 из 100", free, total, err)
	}
}

// Сервер без MLSD, SIZE и EPSV: перечень — через LIST, размер — по перечню
// каталога, пассивный режим — PASV.
func TestServerWithoutExtensions(t *testing.T) {
	srv := startServer(t, withMinimal())
	p := srv.plugin(t, nil)
	ctx := context.Background()
	const key = "sources/src-1/a.bin"

	put(t, p, key, "0123456789")
	put(t, p, "sources/src-2/b.bin", "b")
	if _, err := p.Put(ctx, key, strings.NewReader("x"), goodCreds); !errors.Is(err, ErrExists) {
		t.Fatalf("существующий ключ без SIZE: %v", err)
	}
	if got, err := p.List(ctx, "sources/src-1", goodCreds); err != nil || !equal(got, []string{key}) {
		t.Fatalf("List через LIST: %v %v", got, err)
	}
	if ok, err := p.CheckIntegrity(ctx, key, 10, goodCreds); err != nil || !ok {
		t.Fatalf("целостность по перечню: %v %v", ok, err)
	}
	if ok, err := p.CheckIntegrity(ctx, "sources/src-1/нет.bin", 10, goodCreds); err != nil || ok {
		t.Fatalf("отсутствующий по перечню: %v %v", ok, err)
	}
	if got := fetchRange(t, p, key, 3, 4); got != "3456" {
		t.Fatalf("кусок = %q", got)
	}
	if _, err := p.Fetch(ctx, "sources/src-3/нет.bin", goodCreds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("отсутствующий ключ: %v", err)
	}
	for range 2 {
		if err := p.Delete(ctx, key, goodCreds); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
}

func TestFTPS(t *testing.T) {
	cert := selfSignedTLS(t)
	for _, mode := range []string{TLSExplicit, TLSImplicit} {
		t.Run(mode, func(t *testing.T) {
			srv := startServer(t, withTLS(cert, mode == TLSImplicit))
			p := srv.plugin(t, map[string]any{"tls": mode, "tls_insecure": true})
			ctx := context.Background()
			const key = "sources/src-1/a.bin"
			payload := randomBytes(t, 300<<10)

			if _, err := p.Put(ctx, key, bytes.NewReader(payload), goodCreds); err != nil {
				t.Fatal(err)
			}
			put(t, p, "sources/src-1/empty.bin", "")
			if got := fetch(t, p, key); !bytes.Equal([]byte(got), payload) {
				t.Fatal("прочитано не то, что записано")
			}
			if got := fetchRange(t, p, key, 1000, 10); got != string(payload[1000:1010]) {
				t.Fatal("диапазон прочитан неверно")
			}
			if got, err := p.List(ctx, "sources/", goodCreds); err != nil || len(got) != 2 {
				t.Fatalf("List: %v %v", got, err)
			}
			if err := p.Delete(ctx, key, goodCreds); err != nil {
				t.Fatal(err)
			}
		})
	}

	// Самоподписанный сертификат без явного согласия оператора — отказ.
	srv := startServer(t, withTLS(cert, false))
	p := srv.plugin(t, map[string]any{"tls": TLSExplicit})
	_, _, err := p.CheckQuota(context.Background(), goodCreds)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("непроверенный сертификат принят: %v", err)
	}
	// Оператору — что делать, а не только английское «x509: …» (v1.21).
	if !strings.Contains(err.Error(), "не проверять сертификат") {
		t.Fatalf("отказ без подсказки: %v", err)
	}
}

// Оборванная сервером передача — не конец файла: иначе ядро приняло бы
// обрубок за целый артефакт.
func TestFetchDetectsServerSideAbort(t *testing.T) {
	srv := startServer(t, withTruncatedRetr())
	p := srv.plugin(t, nil)
	const key = "sources/src-1/a.bin"
	const size = 64 << 10
	put(t, p, key, strings.Repeat("x", size))

	r, err := p.Fetch(context.Background(), key, goodCreds)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	_ = r.Close()
	if err == nil {
		t.Fatalf("обрыв передачи не замечен: прочитано %d байт из %d", len(got), size)
	}
}

// Ключ появился, пока шла заливка: RNTO затёр бы его молча, поэтому перед
// переименованием плагин смотрит ещё раз.
func TestPutDoesNotOverwriteKeyThatAppearedDuringUpload(t *testing.T) {
	srv := startServer(t, withOnStored(func(local string) {
		if i := strings.LastIndex(local, partMarker); i > 0 {
			_ = os.WriteFile(local[:i], []byte("чужая"), 0o640)
		}
	}))
	p := srv.plugin(t, nil)
	const key = "sources/src-1/a.bin"

	if _, err := p.Put(context.Background(), key, strings.NewReader("наша"), goodCreds); !errors.Is(err, ErrExists) {
		t.Fatalf("ожидался ErrExists, получено %v", err)
	}
	if got := fetch(t, p, key); got != "чужая" {
		t.Fatalf("появившийся ключ затёрт: %q", got)
	}
	if files := srv.files(t); len(files) != 1 {
		t.Fatalf("временный файл не убран: %v", files)
	}
}

func TestFetchHonoursContextCancel(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	const key = "sources/src-1/big.bin"
	if _, err := p.Put(context.Background(), key, bytes.NewReader(randomBytes(t, 1<<20)), goodCreds); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, err := p.Fetch(ctx, key, goodCreds)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.ReadFull(r, make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := io.ReadAll(r); !errors.Is(err, context.Canceled) {
		t.Fatalf("чтение после отмены: %v", err)
	}
}

func TestManifestIsHonest(t *testing.T) {
	m := (&Plugin{}).Manifest()
	if m.PluginType != "ftp" || !m.SupportsStreaming || !m.SupportsRangeRead {
		t.Fatalf("манифест: %+v", m)
	}
	// Кто знает пароль, тот и удаляет: объявить immutable — значит разрешить
	// ядру не удалять и не бояться.
	if m.IsImmutable || m.SupportsResume {
		t.Fatalf("манифест обещает лишнее: %+v", m)
	}
}

// --- помощники ---

func offlinePlugin(t *testing.T) *Plugin {
	t.Helper()
	p, err := New(json.RawMessage(`{"host":"127.0.0.1","port":1,"path":"` + testBase + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func put(t *testing.T, p *Plugin, key, body string) int64 {
	t.Helper()
	n, err := p.Put(context.Background(), key, strings.NewReader(body), goodCreds)
	if err != nil {
		t.Fatalf("Put(%s): %v", key, err)
	}
	return n
}

func fetch(t *testing.T, p *Plugin, key string) string {
	t.Helper()
	r, err := p.Fetch(context.Background(), key, goodCreds)
	if err != nil {
		t.Fatalf("Fetch(%s): %v", key, err)
	}
	return readAll(t, r)
}

func fetchRange(t *testing.T, p *Plugin, key string, offset, length int64) string {
	t.Helper()
	r, err := p.FetchRange(context.Background(), key, offset, length, goodCreds)
	if err != nil {
		t.Fatalf("FetchRange(%s, %d, %d): %v", key, offset, length, err)
	}
	return readAll(t, r)
}

func readAll(t *testing.T, r io.ReadCloser) string {
	t.Helper()
	got, err := io.ReadAll(r)
	if cerr := r.Close(); cerr != nil {
		t.Fatalf("закрыть чтение: %v", cerr)
	}
	if err != nil {
		t.Fatalf("прочитать: %v", err)
	}
	return string(got)
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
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

// cancellingReader отдаёт первый кусок и отменяет контекст — как остановка
// задачи посреди заливки. Дальше читать его не должны.
type cancellingReader struct {
	cancel func()
	reads  int
}

func (r *cancellingReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads > 1 {
		return 0, errors.New("чтение после отмены")
	}
	r.cancel()
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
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

// --- FTP-сервер для тестов ---

// testServer — FTP-сервер внутри теста: ровно то, что нужно плагину и
// клиенту jlaffaye/ftp. Корень сервера — временный каталог. Каждое
// управляющее соединение обслуживается своей горутиной, передачи данных —
// в ней же, по очереди.
type testServer struct {
	root     string
	ln       net.Listener
	tlsCfg   *tls.Config // не nil — сервер умеет TLS
	implicit bool        // TLS с первого байта
	minimal  bool        // без MLST, SIZE и EPSV: запасные пути клиента
	// truncate — RETR отдаёт половину файла и сообщает 426: обрыв на стороне сервера.
	truncate bool
	// onStored — зовётся после приёма файла, до итога 226.
	onStored func(local string)

	wg    sync.WaitGroup
	mu    sync.Mutex
	conns map[net.Conn]struct{} // nil — сервер остановлен
}

type serverOption func(*testServer)

func withMinimal() serverOption { return func(s *testServer) { s.minimal = true } }

func withTruncatedRetr() serverOption { return func(s *testServer) { s.truncate = true } }

func withOnStored(fn func(local string)) serverOption {
	return func(s *testServer) { s.onStored = fn }
}

func withTLS(cfg *tls.Config, implicit bool) serverOption {
	return func(s *testServer) { s.tlsCfg, s.implicit = cfg, implicit }
}

func startServer(t *testing.T, opts ...serverOption) *testServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &testServer{root: t.TempDir(), ln: ln, conns: map[net.Conn]struct{}{}}
	for _, o := range opts {
		o(s)
	}
	s.wg.Add(1)
	go s.acceptLoop()
	// Остановка — раньше уборки временного каталога (очистка идёт в обратном
	// порядке): открытое Windows удалить не даст.
	t.Cleanup(s.stop)
	return s
}

func (s *testServer) plugin(t *testing.T, extra map[string]any) *Plugin {
	t.Helper()
	cfg := map[string]any{"host": "127.0.0.1", "port": s.ln.Addr().(*net.TCPAddr).Port, "path": testBase}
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

func (s *testServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		if !s.track(conn) {
			_ = conn.Close()
			return
		}
		s.wg.Add(1)
		go s.serve(conn)
	}
}

func (s *testServer) track(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns == nil {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *testServer) untrack(c net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
}

func (s *testServer) stop() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.conns = nil
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *testServer) local(p string) string {
	return filepath.Join(s.root, filepath.FromSlash(path.Clean("/"+p)))
}

func (s *testServer) isDir(p string) bool { return isDir(s.local(p)) }

func (s *testServer) writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.WriteFile(s.local(p), []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
}

// files — все файлы на сервере, пути от корня через «/».
func (s *testServer) files(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(s.root, p)
		out = append(out, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

// ftpConn — состояние одного управляющего соединения.
type ftpConn struct {
	srv        *testServer
	conn       net.Conn
	tc         *textproto.Conn
	user       string
	logged     bool
	prot       bool // PROT P: данные под TLS
	cwd        string
	rest       int64
	renameFrom string
	dataLn     net.Listener
}

func (s *testServer) serve(raw net.Conn) {
	defer s.wg.Done()
	c := &ftpConn{srv: s, cwd: "/"}
	if s.implicit {
		c.setConn(tls.Server(raw, s.tlsCfg))
	} else {
		c.setConn(raw)
	}
	defer func() {
		c.closeData()
		_ = c.conn.Close()
		s.untrack(raw)
	}()
	c.reply(220, "тестовый сервер готов")
	for {
		line, err := c.tc.ReadLine()
		if err != nil {
			return
		}
		cmd, arg, _ := strings.Cut(line, " ")
		if !c.handle(strings.ToUpper(cmd), arg) {
			return
		}
	}
}

func (c *ftpConn) setConn(conn net.Conn) {
	c.conn, c.tc = conn, textproto.NewConn(conn)
}

func (c *ftpConn) reply(code int, format string, args ...any) {
	_ = c.tc.PrintfLine("%d %s", code, fmt.Sprintf(format, args...))
}

// handle выполняет команду; false — сессия окончена.
func (c *ftpConn) handle(cmd, arg string) bool {
	switch cmd {
	case "USER":
		c.user, c.logged = arg, false
		c.reply(331, "нужен пароль")
	case "PASS":
		c.logged = c.user == testUser && arg == testPass
		if c.logged {
			c.reply(230, "вход выполнен")
		} else {
			c.reply(530, "Login incorrect.")
		}
	case "AUTH":
		if c.srv.tlsCfg == nil || c.srv.implicit || !strings.EqualFold(arg, "TLS") {
			c.reply(502, "AUTH %s не поддерживается", arg)
			return true
		}
		c.reply(234, "переходим на TLS")
		c.setConn(tls.Server(c.conn, c.srv.tlsCfg))
	case "FEAT":
		feats := []string{"UTF8"}
		if !c.srv.minimal {
			feats = append(feats, "MLST type*;size*;modify*;", "SIZE", "REST STREAM", "EPSV")
		}
		if c.srv.tlsCfg != nil {
			feats = append(feats, "PBSZ", "PROT")
			if !c.srv.implicit {
				feats = append(feats, "AUTH TLS")
			}
		}
		_ = c.tc.PrintfLine("211-Возможности:")
		for _, f := range feats {
			_ = c.tc.PrintfLine(" %s", f)
		}
		c.reply(211, "конец")
	case "SYST":
		c.reply(215, "UNIX Type: L8")
	case "OPTS", "TYPE", "PBSZ", "NOOP":
		c.reply(200, "ок")
	case "PROT":
		c.prot = strings.EqualFold(arg, "P") && c.srv.tlsCfg != nil
		c.reply(200, "ок")
	case "QUIT":
		c.reply(221, "до свидания")
		return false
	default:
		if !c.logged {
			c.reply(530, "сначала вход")
			return true
		}
		c.handleFile(cmd, arg)
	}
	return true
}

func (c *ftpConn) handleFile(cmd, arg string) {
	p, local := c.resolve(arg)
	switch cmd {
	case "PWD":
		c.reply(257, "\"%s\" — текущий каталог", c.cwd)
	case "CWD":
		if !isDir(local) {
			c.reply(550, "нет каталога")
			return
		}
		c.cwd = p
		c.reply(250, "ок")
	case "MKD":
		if err := os.Mkdir(local, 0o750); err != nil {
			c.reply(550, "каталог не создан")
			return
		}
		c.reply(257, "\"%s\" создан", p)
	case "RMD":
		if !isDir(local) || os.Remove(local) != nil {
			c.reply(550, "каталог не удалён")
			return
		}
		c.reply(250, "ок")
	case "DELE":
		if !isFile(local) || os.Remove(local) != nil {
			c.reply(550, "файл не удалён")
			return
		}
		c.reply(250, "ок")
	case "SIZE":
		if c.srv.minimal {
			c.reply(502, "SIZE не поддерживается")
			return
		}
		fi, err := os.Stat(local)
		if err != nil || !fi.Mode().IsRegular() {
			c.reply(550, "нет файла")
			return
		}
		c.reply(213, "%d", fi.Size())
	case "RNFR":
		if _, err := os.Stat(local); err != nil {
			c.reply(550, "нет файла")
			return
		}
		c.renameFrom = local
		c.reply(350, "куда?")
	case "RNTO":
		from := c.renameFrom
		c.renameFrom = ""
		if from == "" {
			c.reply(503, "сначала RNFR")
			return
		}
		if err := os.Rename(from, local); err != nil {
			c.reply(550, "не переименован")
			return
		}
		c.reply(250, "ок")
	case "REST":
		n, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || n < 0 {
			c.reply(501, "плохое смещение")
			return
		}
		c.rest = n
		c.reply(350, "с %d", n)
	case "EPSV":
		if c.srv.minimal {
			c.reply(502, "EPSV не поддерживается")
			return
		}
		port, err := c.passive()
		if err != nil {
			c.reply(425, "нет порта данных")
			return
		}
		c.reply(229, "Entering Extended Passive Mode (|||%d|)", port)
	case "PASV":
		port, err := c.passive()
		if err != nil {
			c.reply(425, "нет порта данных")
			return
		}
		c.reply(227, "Entering Passive Mode (127,0,0,1,%d,%d)", port/256, port%256)
	case "STOR":
		c.rest = 0
		if !isDir(filepath.Dir(local)) {
			c.refuseData(550, "нет каталога")
			return
		}
		c.transfer(func(data io.ReadWriter) error {
			// Принятое пишется и при обрыве — как у настоящих серверов.
			body, rerr := io.ReadAll(data)
			if err := os.WriteFile(local, body, 0o640); err != nil {
				return err
			}
			if rerr == nil && c.srv.onStored != nil {
				c.srv.onStored(local)
			}
			return rerr
		})
	case "RETR":
		offset := c.rest
		c.rest = 0
		if !isFile(local) {
			c.refuseData(550, "нет файла")
			return
		}
		// Целиком заранее: открытый файл Windows не дал бы удалить следующей
		// командой теста.
		body, err := os.ReadFile(local)
		if err != nil || offset > int64(len(body)) {
			c.refuseData(550, "файл не читается")
			return
		}
		c.transfer(func(data io.ReadWriter) error {
			if c.srv.truncate {
				_, _ = data.Write(body[offset : offset+(int64(len(body))-offset)/2])
				return errors.New("диск сервера отказал посреди чтения")
			}
			_, err := data.Write(body[offset:])
			return err
		})
	case "MLSD", "LIST":
		if cmd == "MLSD" && c.srv.minimal {
			c.refuseData(502, "MLSD не поддерживается")
			return
		}
		listing, ok := c.listing(cmd == "MLSD", p, local)
		if !ok {
			c.refuseData(550, "нет каталога")
			return
		}
		c.transfer(func(data io.ReadWriter) error {
			_, err := data.Write(listing)
			return err
		})
	default:
		c.reply(502, "%s не поддерживается", cmd)
	}
}

// resolve — путь команды на сервере и на диске; выше корня не выпускает.
func (c *ftpConn) resolve(arg string) (string, string) {
	p := arg
	if !strings.HasPrefix(p, "/") {
		p = path.Join(c.cwd, p)
	}
	p = path.Clean("/" + p)
	return p, c.srv.local(p)
}

func (c *ftpConn) listing(mlsd bool, p, local string) ([]byte, bool) {
	entries, err := os.ReadDir(local)
	if err != nil {
		return nil, false
	}
	var buf bytes.Buffer
	if mlsd {
		// Как у иных серверов: сам каталог (полным путём) и родитель — тоже в перечне.
		fmt.Fprintf(&buf, "type=cdir;modify=20260101000000; %s\r\n", p)
		buf.WriteString("type=pdir;modify=20260101000000; ..\r\n")
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		modify := info.ModTime().UTC().Format("20060102150405")
		switch {
		case mlsd && e.IsDir():
			fmt.Fprintf(&buf, "type=dir;modify=%s; %s\r\n", modify, e.Name())
		case mlsd:
			fmt.Fprintf(&buf, "type=file;size=%d;modify=%s; %s\r\n", info.Size(), modify, e.Name())
		case e.IsDir():
			fmt.Fprintf(&buf, "drwxr-xr-x 1 ftp ftp 0 Jan 01 2026 %s\r\n", e.Name())
		default:
			fmt.Fprintf(&buf, "-rw-r--r-- 1 ftp ftp %d Jan 01 2026 %s\r\n", info.Size(), e.Name())
		}
	}
	return buf.Bytes(), true
}

func (c *ftpConn) passive() (int, error) {
	c.closeData()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	c.dataLn = ln
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func (c *ftpConn) closeData() {
	if c.dataLn != nil {
		_ = c.dataLn.Close()
		c.dataLn = nil
	}
}

// refuseData — отказ в команде с данными: клиент уже подключился к порту
// данных, его надо закрыть.
func (c *ftpConn) refuseData(code int, msg string) {
	c.closeData()
	c.reply(code, "%s", msg)
}

// transfer — поток данных под командой: 150, TLS при PROT P, работа, закрытие
// потока и только потом итог (226 или 426).
func (c *ftpConn) transfer(work func(data io.ReadWriter) error) {
	ln := c.dataLn
	c.dataLn = nil
	if ln == nil {
		c.reply(425, "сначала EPSV или PASV")
		return
	}
	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	raw, err := ln.Accept()
	_ = ln.Close()
	if err != nil {
		c.reply(425, "клиент не подключился")
		return
	}
	if !c.srv.track(raw) {
		_ = raw.Close()
		return
	}
	defer c.srv.untrack(raw)
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))

	var data net.Conn = raw
	c.reply(150, "открываю поток данных")
	if c.prot {
		tc := tls.Server(raw, c.srv.tlsCfg)
		if err := tc.Handshake(); err != nil {
			_ = raw.Close()
			c.reply(425, "TLS потока данных не поднялся")
			return
		}
		data = tc
	}
	err = work(data)
	_ = data.Close()
	if err != nil {
		c.reply(426, "передача прервана")
		return
	}
	c.reply(226, "передача завершена")
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// Недописанное упавшим процессом убирается под префиксом; готовые ключи и
// чужие каталоги не трогаются (v1.22).
func TestSweepPartials(t *testing.T) {
	srv := startServer(t)
	p := srv.plugin(t, nil)
	put(t, p, "sources/src-1/a.bin", "готово")
	base := filepath.Join(srv.root, filepath.FromSlash(strings.TrimPrefix(testBase, "/")))
	partials := []string{"sources/src-1/a.bin.part-0123456789abcdef", "sources/src-2/b.bin.part-0123456789abcdef"}
	for _, rel := range partials {
		full := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("обрубок"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	n, err := p.SweepPartials(context.Background(), "sources/src-1/", goodCreds)
	if err != nil || n != 1 {
		t.Fatalf("убрано %d, ошибка %v; ожидался 1", n, err)
	}
	if _, err := os.Stat(filepath.Join(base, filepath.FromSlash(partials[0]))); !os.IsNotExist(err) {
		t.Fatal("недописанный под префиксом остался")
	}
	if _, err := os.Stat(filepath.Join(base, filepath.FromSlash(partials[1]))); err != nil {
		t.Fatal("тронут недописанный другой базы")
	}
	if got := fetch(t, p, "sources/src-1/a.bin"); got != "готово" {
		t.Fatal("тронут готовый артефакт")
	}
}
