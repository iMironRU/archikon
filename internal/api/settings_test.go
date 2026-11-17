package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
)

// Выпущенный токен работает с ролью, с которой выпущен; значение отдаётся
// один раз, в базе — только хеш (v1.11).
func TestIssuedTokenWorks(t *testing.T) {
	env := newEnv(t, true)

	rec := env.do(t, http.MethodPost, "/api/v1/tokens", operatorToken,
		map[string]string{"name": "дежурный телефон", "role": RoleViewer})
	if rec.Code != http.StatusCreated {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	issued := decode[map[string]string](t, rec)
	token := issued["token"]
	if token == "" {
		t.Fatal("токен не отдан")
	}

	var stored string
	if err := env.db.QueryRow(`SELECT token_hash FROM S_ApiTokens WHERE id = ?`, issued["id"]).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == token || stored != hashToken(token) {
		t.Fatal("в базе не хеш токена")
	}

	if rec := env.do(t, http.MethodGet, "/api/v1/sources", token, nil); rec.Code != http.StatusOK {
		t.Fatalf("чтение выпущенным токеном: код %d", rec.Code)
	}
	if rec := env.do(t, http.MethodPost, "/api/v1/tokens", token,
		map[string]string{"name": "себе", "role": RoleOperator}); rec.Code != http.StatusForbidden {
		t.Fatalf("наблюдатель выпустил токен: код %d", rec.Code)
	}
}

// Отозванный токен больше не пускает; строка остаётся для аудита.
func TestRevokedTokenRefused(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPost, "/api/v1/tokens", operatorToken,
		map[string]string{"name": "подрядчик", "role": RoleOperator})
	issued := decode[map[string]string](t, rec)

	rec = env.do(t, http.MethodDelete, "/api/v1/tokens/"+issued["id"], operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("отзыв: код %d: %s", rec.Code, rec.Body)
	}
	if rec := env.do(t, http.MethodGet, "/api/v1/sources", issued["token"], nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("отозванный токен: код %d, ожидался 401", rec.Code)
	}

	rec = env.do(t, http.MethodGet, "/api/v1/tokens", operatorToken, nil)
	var found bool
	for _, tok := range decode[[]tokenView](t, rec) {
		if tok.ID == issued["id"] {
			found = tok.RevokedAt != nil
		}
	}
	if !found {
		t.Fatal("отозванный токен пропал из списка или не отмечен")
	}
}

// Последний действующий токен оператора не отзывается: иначе менять инстанс
// стало бы нечем. Токен из окружения из интерфейса не отзывается вовсе.
func TestLastOperatorTokenGuard(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPost, "/api/v1/tokens", operatorToken,
		map[string]string{"name": "основной", "role": RoleOperator})
	issued := decode[map[string]string](t, rec)

	// Без операторского токена в окружении выпущенный — последний.
	env.server.Tokens = map[string]string{viewerToken: RoleViewer}
	rec = env.do(t, http.MethodDelete, "/api/v1/tokens/"+issued["id"], issued["token"], nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("отзыв последнего: код %d, ожидался 409: %s", rec.Code, rec.Body)
	}

	rec = env.do(t, http.MethodDelete, "/api/v1/tokens/env-operator", issued["token"], nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("отзыв токена окружения: код %d, ожидался 409", rec.Code)
	}
}

// Список отмечает токен, которым пришёл запрос, и не показывает наблюдателю.
func TestTokenListMarksCurrent(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodGet, "/api/v1/tokens", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d", rec.Code)
	}
	var current string
	for _, tok := range decode[[]tokenView](t, rec) {
		if tok.Current {
			current = tok.ID
		}
	}
	if current != "env-operator" {
		t.Fatalf("текущий токен %q, ожидался env-operator", current)
	}
	if rec := env.do(t, http.MethodGet, "/api/v1/tokens", viewerToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("наблюдатель видит токены: код %d", rec.Code)
	}
}

// fakeSelfBackup — исполнитель, который только считает просьбы.
type fakeSelfBackup struct {
	runs int
	off  bool
}

func (f *fakeSelfBackup) Status(context.Context) (SelfBackupStatus, error) {
	return SelfBackupStatus{Source: "setting"}, nil
}

func (f *fakeSelfBackup) RunNow() error {
	if f.off {
		return ErrSelfBackupOff
	}
	f.runs++
	return nil
}

// Смена passphrase: инстанс открывается новой фразой, и сразу снимается
// самобэкап — прежние открываются прежней (v1.11).
func TestChangePassphrase(t *testing.T) {
	env := newEnv(t, true)
	env.server.KDF = testKDF
	sb := &fakeSelfBackup{}
	env.server.SelfBackup = sb

	rec := env.do(t, http.MethodPut, "/api/v1/instance/passphrase", operatorToken,
		map[string]string{"current": passphrase, "new": "новая фраза подлиннее"})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	if decode[map[string]string](t, rec)["selfbackup"] != "запущен" || sb.runs != 1 {
		t.Fatalf("самобэкап после смены не запущен: %s", rec.Body)
	}
	if _, err := crypto.Unlock(context.Background(), env.db, "новая фраза подлиннее"); err != nil {
		t.Fatalf("новая фраза не открывает: %v", err)
	}
	if _, err := crypto.Unlock(context.Background(), env.db, passphrase); !errors.Is(err, crypto.ErrWrongPassphrase) {
		t.Fatalf("старая фраза: %v, ожидался отказ", err)
	}
}

func TestChangePassphraseRefusals(t *testing.T) {
	cases := []struct {
		name, current, next string
		code                int
	}{
		{"неверная текущая", "не та фраза", "новая фраза подлиннее", http.StatusForbidden},
		{"короткая новая", passphrase, "коротко", http.StatusBadRequest},
		{"та же самая", "одинаковая фраза", "одинаковая фраза", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t, true)
			env.server.KDF = testKDF
			rec := env.do(t, http.MethodPut, "/api/v1/instance/passphrase", operatorToken,
				map[string]string{"current": tc.current, "new": tc.next})
			if rec.Code != tc.code {
				t.Fatalf("код %d, ожидался %d: %s", rec.Code, tc.code, rec.Body)
			}
			if _, err := crypto.Unlock(context.Background(), env.db, passphrase); err != nil {
				t.Fatalf("после отказа прежняя фраза не открывает: %v", err)
			}
		})
	}
}

// Настройка самобэкапа — намерение InstanceSetting: в журнале и в проекции.
func TestSelfBackupSettingIsIntent(t *testing.T) {
	env := newEnv(t, true)

	rec := env.do(t, http.MethodPut, "/api/v1/settings/selfbackup", operatorToken,
		map[string]string{"destination_id": "dst-1", "every": "6h"})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	var journaled int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM S_IntentJournal
		WHERE entity_type = ? AND entity_id = ?`, intent.EntityInstanceSetting, intent.SettingSelfBackup).Scan(&journaled); err != nil {
		t.Fatal(err)
	}
	var value string
	if err := env.db.QueryRow(`SELECT value FROM R_InstanceSettings WHERE key = ?`, intent.SettingSelfBackup).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if journaled != 1 || value != `{"destination_id":"dst-1","every":"6h"}` {
		t.Fatalf("журнал %d, проекция %s", journaled, value)
	}

	for _, bad := range []map[string]string{
		{"destination_id": "dst-1", "every": "5m"},
		{"destination_id": "dst-1", "every": "ежедневно"},
	} {
		if rec := env.do(t, http.MethodPut, "/api/v1/settings/selfbackup", operatorToken, bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("%v: код %d, ожидался 400", bad, rec.Code)
		}
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/settings/selfbackup", operatorToken,
		map[string]string{"destination_id": "dst-нет", "every": "6h"}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("чужое назначение: код %d, ожидался 422", rec.Code)
	}
}

func TestSelfBackupRunNow(t *testing.T) {
	env := newEnv(t, true)
	sb := &fakeSelfBackup{}
	env.server.SelfBackup = sb
	if rec := env.do(t, http.MethodPost, "/api/v1/settings/selfbackup/run", operatorToken, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("код %d", rec.Code)
	}
	sb.off = true
	if rec := env.do(t, http.MethodPost, "/api/v1/settings/selfbackup/run", operatorToken, nil); rec.Code != http.StatusConflict {
		t.Fatalf("не настроен: код %d, ожидался 409", rec.Code)
	}
}

// Шапке — имя машины, роль и имя токена; самого токена в ответе нет (v1.14).
func TestMe(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodGet, "/api/v1/me", viewerToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d", rec.Code)
	}
	me := decode[map[string]string](t, rec)
	if me["role"] != RoleViewer || me["token_name"] != "ARCHIKON_TOKEN_VIEWER" || me["instance"] == "" || me["mode"] != ModeNormal {
		t.Fatalf("me: %v", me)
	}
	if strings.Contains(rec.Body.String(), viewerToken) {
		t.Fatal("в ответе сам токен")
	}
}

// Настройка поиска баз (v1.24): кривой период, частый проход и неполный
// путь — 400; верная уходит в журнал без повторов путей.
func TestScanSettings(t *testing.T) {
	env := newEnv(t, true)
	put := func(body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		return env.do(t, http.MethodPut, "/api/v1/settings/scan", operatorToken, body)
	}
	for name, body := range map[string]map[string]any{
		"кривой период":    {"every": "часто", "srvinfo": true},
		"чаще минуты":      {"every": "30s", "srvinfo": true},
		"неполный путь":    {"every": "15m", "dirs": []string{`Bases\1C`}},
		"неполный кластер": {"every": "15m", "srvinfo": true, "srvinfo_paths": []string{"srvinfo"}},
	} {
		if rec := put(body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: код %d, ожидался 400", name, rec.Code)
		}
	}
	rec := put(map[string]any{"every": "30m", "srvinfo": true, "v8i": true,
		"dirs": []string{`D:\Bases`, `d:/bases/`, `\\nas\1c`, " "}})
	if rec.Code != http.StatusOK {
		t.Fatalf("верная настройка: код %d: %s", rec.Code, rec.Body)
	}
	var raw string
	if err := env.db.QueryRow(`SELECT value FROM R_InstanceSettings WHERE key = 'scan'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var saved intent.ScanSetting
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Every != "30m" || !saved.SrvInfo || !saved.V8i || len(saved.Dirs) != 2 {
		t.Fatalf("сохранено: %+v", saved)
	}
	if rec := put(map[string]any{"every": "0"}); rec.Code != http.StatusOK {
		t.Fatalf("выключить: код %d", rec.Code)
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/settings/scan", viewerToken, map[string]any{"every": "0"}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer: код %d", rec.Code)
	}
}

// Кластерный пароль ras уходит в keyring (ScopeRas), а не в журнал намерений
// (инв. 15): в сохранённой настройке остаются только адрес и логин.
func TestScanSettingsRasPasswordToKeyring(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPut, "/api/v1/settings/scan", operatorToken, map[string]any{
		"every": "1h",
		"ras":   []map[string]string{{"address": "srv:1545", "user": "admin", "password": "секрет-кластера"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "секрет-кластера") {
		t.Fatal("пароль вернулся в ответе")
	}

	raw, err := env.keys.Secret(t.Context(), crypto.ScopeRas, "srv:1545")
	if err != nil || string(raw) != "секрет-кластера" {
		t.Fatalf("пароль не лёг в секреты: %v (%q)", err, raw)
	}

	var stored string
	if err := env.db.QueryRow(`SELECT value FROM R_InstanceSettings WHERE key = 'scan'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "секрет-кластера") {
		t.Fatal("пароль попал в журнал намерений")
	}
	var saved intent.ScanSetting
	if err := json.Unmarshal([]byte(stored), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Ras) != 1 || saved.Ras[0].Address != "srv:1545" || saved.Ras[0].User != "admin" || saved.Ras[0].Password != "" {
		t.Fatalf("сохранено: %+v", saved.Ras)
	}
}
