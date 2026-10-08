package main

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/store"
)

// Инстанс с ключами без подходящей фразы — LOCKED, а не падение (§12.2,
// v1.11): после смены фразы в интерфейсе и забытой переменной службы демон
// ждёт фразу в PWA.
func TestLockedStartWaitsForUnlock(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := crypto.Initialize(context.Background(), db, "настоящая фраза", crypto.KDFParams{N: 1 << 10, R: 8, P: 1}); err != nil {
		t.Fatal(err)
	}

	for _, pass := range []string{"", "старая фраза"} {
		kr, err := unlockOrInitialize(db, true, pass)
		if err != nil || kr != nil {
			t.Fatalf("фраза %q: ключи %v, ошибка %v — ожидался LOCKED без ошибки", pass, kr != nil, err)
		}
	}

	t.Setenv("ARCHIKON_TOKEN_OPERATOR", "токен-оператора")
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		kr  *crypto.Keyring
		err error
	}
	done := make(chan result, 1)
	go func() {
		kr, err := waitUnlock(ctx, db, addr)
		done <- result{kr, err}
	}()

	base := "http://" + addr + "/api/v1"
	waitFor(t, func() bool {
		res, err := http.Get(base + "/state")
		if err != nil {
			return false
		}
		defer res.Body.Close()
		return res.StatusCode == http.StatusOK
	})

	unlock := func(pass string) int {
		req, _ := http.NewRequest(http.MethodPost, base+"/auth/unlock",
			strings.NewReader(`{"passphrase":"`+pass+`"}`))
		req.Header.Set("Authorization", "Bearer токен-оператора")
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if code := unlock("старая фраза"); code != http.StatusUnauthorized {
		t.Fatalf("неверная фраза: код %d", code)
	}
	if code := unlock("настоящая фраза"); code != http.StatusOK {
		t.Fatalf("верная фраза: код %d", code)
	}

	select {
	case r := <-done:
		if r.err != nil || r.kr == nil {
			t.Fatalf("после разблокировки: ключи %v, ошибка %v", r.kr != nil, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("демон не дождался разблокировки")
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("не дождались")
}

// Чистый старт без фразы — RECOVERY; новый экземпляр, заведённый из PWA,
// отдаёт ключи, и демон работает дальше без перезапуска (v1.17).
func TestCleanStartInitializesFromUI(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		kr  *crypto.Keyring
		err error
	}
	done := make(chan result, 1)
	go func() {
		kr, err := serveRecovery(ctx, db, filepath.Join(t.TempDir(), "restored"), addr)
		done <- result{kr, err}
	}()

	base := "http://" + addr + "/api/v1"
	waitFor(t, func() bool {
		res, err := http.Get(base + "/state")
		if err != nil {
			return false
		}
		defer res.Body.Close()
		return res.StatusCode == http.StatusOK
	})

	res, err := http.Post(base+"/recovery/initialize", "application/json",
		strings.NewReader(`{"passphrase":"фраза нового экземпляра"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("новый экземпляр: код %d", res.StatusCode)
	}

	select {
	case r := <-done:
		if r.err != nil || r.kr == nil {
			t.Fatalf("после нового экземпляра: ключи %v, ошибка %v", r.kr != nil, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("демон не узнал о новом экземпляре")
	}
	if has, err := hasMasterKeys(db); err != nil || !has {
		t.Fatalf("мастер-ключ не заведён: %v %v", has, err)
	}
}
