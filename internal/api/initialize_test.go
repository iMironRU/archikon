package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/store"
)

// newCleanEnv — чистый инстанс (RECOVERY): ни ключей, ни токенов в окружении,
// как на только что установленной машине.
func newCleanEnv(t *testing.T) *testEnv {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	instance, err := NewInstance(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{DB: db, Instance: instance, KDF: testKDF, Version: "0.1.0"}
	return &testEnv{db: db, server: server, http: server.Handler()}
}

// Новый экземпляр из PWA (v1.17): ключи под фразой оператора и первый токен
// оператора; режим NORMAL сразу, фраза потом открывает ключи.
func TestRecoveryInitialize(t *testing.T) {
	env := newCleanEnv(t)

	rec := env.do(t, http.MethodPost, "/api/v1/recovery/initialize", "",
		map[string]string{"passphrase": "фраза нового экземпляра", "token_name": "ноутбук админа"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	res := decode[map[string]string](t, rec)
	if res["mode"] != ModeNormal || !strings.HasPrefix(res["token"], "ark_") || res["token_name"] != "ноутбук админа" {
		t.Fatalf("ответ: %v", res)
	}
	if env.server.Instance.Mode() != ModeNormal {
		t.Fatalf("режим %s", env.server.Instance.Mode())
	}
	select {
	case <-env.server.Instance.Unlocked():
	default:
		t.Fatal("демон не узнал бы, что ключи заведены: Unlocked не закрыт")
	}

	// Выданный токен — операторский и работает сразу.
	rec = env.do(t, http.MethodGet, "/api/v1/me", res["token"], nil)
	me := decode[map[string]string](t, rec)
	if rec.Code != http.StatusOK || me["role"] != RoleOperator || me["version"] != "0.1.0" {
		t.Fatalf("/me: код %d: %v", rec.Code, me)
	}
	// Фраза открывает заведённые ключи (так будет после перезапуска — LOCKED).
	if _, err := crypto.Unlock(context.Background(), env.db, "фраза нового экземпляра"); err != nil {
		t.Fatalf("фраза не открывает ключи: %v", err)
	}

	// Второй раз — уже не чистый: путь закрыт токеном, а с токеном — 409.
	rec = env.do(t, http.MethodPost, "/api/v1/recovery/initialize", "",
		map[string]string{"passphrase": "чужая фраза подлиннее"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("повтор без токена: код %d", rec.Code)
	}
	rec = env.do(t, http.MethodPost, "/api/v1/recovery/initialize", res["token"],
		map[string]string{"passphrase": "чужая фраза подлиннее"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("повтор с токеном: код %d", rec.Code)
	}
}

func TestRecoveryInitializeRefusals(t *testing.T) {
	env := newCleanEnv(t)
	rec := env.do(t, http.MethodPost, "/api/v1/recovery/initialize", "", map[string]string{"passphrase": "коротко"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("короткая фраза: код %d", rec.Code)
	}
	var tokens int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM S_ApiTokens`).Scan(&tokens); err != nil {
		t.Fatal(err)
	}
	if tokens != 0 || env.server.Instance.Mode() != ModeRecovery {
		t.Fatalf("после отказа: токенов %d, режим %s", tokens, env.server.Instance.Mode())
	}

	// Заведённый инстанс (LOCKED) новым экземпляром не перезаписать.
	locked := newEnv(t, false)
	err := locked.server.Instance.Initialize(context.Background(), "любая длинная фраза", testKDF)
	if !errors.Is(err, ErrNotClean) {
		t.Fatalf("Initialize на LOCKED: %v", err)
	}
}

// /state без токена отдаёт версию — установщик проверяет, что поднялась новая.
func TestStateShowsVersion(t *testing.T) {
	env := newCleanEnv(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
	req.RemoteAddr = "127.0.0.1:51234" // локальный браузер: панель по умолчанию только для себя
	env.http.ServeHTTP(rec, req)
	st := decode[map[string]string](t, rec)
	if st["mode"] != ModeRecovery || st["version"] != "0.1.0" {
		t.Fatalf("/state: %v", st)
	}
}

// На чистом инстансе данные — 423 «режим RECOVERY», а не 401: токенов здесь
// ещё нет, и «нужен токен» только запутал бы (v1.19).
func TestRecoveryAnswersLockedNotUnauthorized(t *testing.T) {
	env := newCleanEnv(t)
	rec := env.do(t, http.MethodGet, "/api/v1/catalog", "", nil)
	if rec.Code != http.StatusLocked {
		t.Fatalf("код %d, ожидался 423", rec.Code)
	}
}
