package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
)

// Описание хранилища проверяется при создании (v1.20): кривое — 400 сразу,
// а не первой ночной копией; в журнал ничего не пишется.
func TestCreateDestinationValidatesEndpoint(t *testing.T) {
	env := newEnv(t, true)
	before := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`)

	for name, body := range map[string]map[string]any{
		"без имени":          {"name": "  ", "plugin_type": "local", "endpoint": map[string]string{"path": t.TempDir()}},
		"неизвестный вид":    {"name": "Х", "plugin_type": "webdav", "endpoint": map[string]string{}},
		"папка без пути":     {"name": "Х", "plugin_type": "local", "endpoint": map[string]string{}},
		"S3 без бакета":      {"name": "Х", "plugin_type": "s3", "endpoint": map[string]string{"endpoint": "https://s3.example.ru"}},
		"SFTP без сервера":   {"name": "Х", "plugin_type": "sftp", "endpoint": map[string]string{"path": "/b"}},
		"FTP без сервера":    {"name": "Х", "plugin_type": "ftp", "endpoint": map[string]string{"path": "/b"}},
		"Диск не той схемой": {"name": "Х", "plugin_type": "yandex_disk", "endpoint": map[string]string{"path": "/Архикон"}},
	} {
		t.Run(name, func(t *testing.T) {
			if rec := env.do(t, http.MethodPost, "/api/v1/destinations", operatorToken, body); rec.Code != http.StatusBadRequest {
				t.Fatalf("код %d, ожидался 400: %s", rec.Code, rec.Body)
			}
		})
	}
	if after := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`); after != before {
		t.Fatalf("кривое описание попало в журнал: было %d, стало %d", before, after)
	}

	// Яндекс Диск и FTP с верным описанием заводятся без сети: проверка
	// доступа — отдельно («Проверить доступ»).
	for _, body := range []map[string]any{
		{"name": "Диск", "plugin_type": "yandex_disk", "endpoint": map[string]string{"path": "disk:/Архикон"},
			"credentials": map[string]string{"token": "тестовый"}},
		{"name": "FTP", "plugin_type": "ftp", "endpoint": map[string]any{"host": "ftp.example.ru", "path": "/b", "tls": "explicit"},
			"credentials": map[string]string{"user": "u", "password": "p"}},
	} {
		if rec := env.do(t, http.MethodPost, "/api/v1/destinations", operatorToken, body); rec.Code != http.StatusCreated {
			t.Fatalf("%v: код %d: %s", body["plugin_type"], rec.Code, rec.Body)
		}
	}
}

// Проба до создания (v1.21): доступ проверяется, но ничего не сохраняется —
// ошибка в пароле больше не оставляет мёртвого хранилища.
func TestProbeDestinationSavesNothing(t *testing.T) {
	env := newEnv(t, true)
	before := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`)
	probe := func(body map[string]any) map[string]any {
		t.Helper()
		rec := env.do(t, http.MethodPost, "/api/v1/destinations/probe", operatorToken, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("код %d: %s", rec.Code, rec.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if out := probe(map[string]any{"plugin_type": "local", "endpoint": map[string]string{"path": t.TempDir()}}); out["ok"] != true {
		t.Fatalf("папка недоступна: %v", out)
	}
	// Закрытый порт: отказ — результат пробы, а не ошибка запроса.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().(*net.TCPAddr)
	ln.Close()
	out := probe(map[string]any{"plugin_type": "ftp",
		"endpoint":    map[string]any{"host": "127.0.0.1", "port": addr.Port, "path": "/b"},
		"credentials": map[string]string{"user": "u", "password": "секрет-пробы"}})
	space, _ := out["space"].(map[string]any)
	if out["ok"] != false || space["error"] == "" || space["error"] == nil {
		t.Fatalf("недоступный сервер прошёл пробу: %v", out)
	}
	if strings.Contains(fmt.Sprint(out), "секрет-пробы") {
		t.Fatal("пароль в ответе пробы")
	}

	if rec := env.do(t, http.MethodPost, "/api/v1/destinations/probe", operatorToken,
		map[string]any{"plugin_type": "s3", "endpoint": map[string]string{}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("кривое описание: код %d, ожидался 400", rec.Code)
	}
	if rec := env.do(t, http.MethodPost, "/api/v1/destinations/probe", viewerToken,
		map[string]any{"plugin_type": "local", "endpoint": map[string]string{"path": t.TempDir()}}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer пробует хранилище: код %d, ожидался 403", rec.Code)
	}
	if after := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`); after != before {
		t.Fatalf("проба попала в журнал: было %d, стало %d", before, after)
	}
}

func createDestination(t *testing.T, env *testEnv, body map[string]any) string {
	t.Helper()
	rec := env.do(t, http.MethodPost, "/api/v1/destinations", operatorToken, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("создать хранилище: код %d: %s", rec.Code, rec.Body)
	}
	var out struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.ID
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// Смена доступа (v1.23): проба не прошла — не сохранено ничего, пока
// оператор не попросит; force — креды сменены, следующий For их видит.
func TestDestinationAccessChange(t *testing.T) {
	env := newEnv(t, true)
	ctx := context.Background()
	port := closedPort(t)
	id := createDestination(t, env, map[string]any{"name": "FTP", "plugin_type": "ftp",
		"endpoint":    map[string]any{"host": "127.0.0.1", "port": port, "path": "/b"},
		"credentials": map[string]string{"user": "u", "password": "старый"}})
	credsNow := func() string {
		t.Helper()
		env.server.Registry.Invalidate(id)
		_, creds, err := env.server.Registry.For(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return string(creds)
	}
	access := func(body map[string]any) (int, map[string]any) {
		t.Helper()
		rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/access", operatorToken, body)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	newCreds := map[string]string{"user": "u", "password": "новый"}

	code, out := access(map[string]any{"credentials": newCreds})
	if code != http.StatusOK || out["saved"] != false || out["ok"] != false {
		t.Fatalf("недоступный сервер: код %d, %v", code, out)
	}
	if !strings.Contains(credsNow(), "старый") {
		t.Fatal("креды сменились без пробы и без force")
	}
	if strings.Contains(fmt.Sprint(out), "новый") {
		t.Fatal("пароль в ответе")
	}

	code, out = access(map[string]any{"credentials": newCreds, "force": true})
	if code != http.StatusOK || out["saved"] != true {
		t.Fatalf("force: код %d, %v", code, out)
	}
	if !strings.Contains(credsNow(), "новый") {
		t.Fatal("после force креды прежние")
	}

	if code, _ := access(map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("пустая смена: код %d", code)
	}
	if code, _ := access(map[string]any{"host_key": "SHA256:abc"}); code != http.StatusBadRequest {
		t.Fatalf("ключ сервера у FTP: код %d", code)
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/нет/access", operatorToken, map[string]any{"credentials": newCreds}); rec.Code != http.StatusNotFound {
		t.Fatalf("нет хранилища: код %d", rec.Code)
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/access", viewerToken, map[string]any{"credentials": newCreds}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer меняет доступ: код %d", rec.Code)
	}
}

// SFTP-сервер сменил ключ: новый отпечаток уходит в описание через журнал,
// креды остаются прежними (v1.23).
func TestDestinationAccessHostKey(t *testing.T) {
	env := newEnv(t, true)
	id := createDestination(t, env, map[string]any{"name": "SFTP", "plugin_type": "sftp",
		"endpoint":    map[string]any{"host": "127.0.0.1", "port": closedPort(t), "path": "/b", "host_key": "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		"credentials": map[string]string{"user": "u", "password": "p"}})
	before := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`)

	if rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/access", operatorToken,
		map[string]any{"host_key": "не отпечаток", "force": true}); rec.Code != http.StatusBadRequest {
		t.Fatalf("кривой отпечаток: код %d", rec.Code)
	}
	rec := env.do(t, http.MethodPut, "/api/v1/destinations/"+id+"/access", operatorToken,
		map[string]any{"host_key": "SHA256:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", "force": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("смена ключа: код %d: %s", rec.Code, rec.Body)
	}
	var endpoint string
	if err := env.db.QueryRow(`SELECT connection_endpoint FROM R_Destinations WHERE id = ?`, id).Scan(&endpoint); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(endpoint, "SHA256:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB") || !strings.Contains(endpoint, `"path":"/b"`) {
		t.Fatalf("описание после смены ключа: %s", endpoint)
	}
	if after := countRows(t, env, `SELECT COUNT(*) FROM S_IntentJournal`); after != before+1 {
		t.Fatalf("смена ключа мимо журнала: было %d, стало %d", before, after)
	}
}

// Удаляется только неиспользованное хранилище (v1.23): с копиями, в
// действующей политике — 409 с причиной.
func TestDeleteDestination(t *testing.T) {
	env := newEnv(t, true)
	id := createDestination(t, env, map[string]any{"name": "Ошибка", "plugin_type": "ftp",
		"endpoint":    map[string]any{"host": "127.0.0.1", "path": "/b"},
		"credentials": map[string]string{"user": "u", "password": "p"}})
	if rec := env.do(t, http.MethodPost, "/api/v1/destinations/"+id+"/check", operatorToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("замер: код %d", rec.Code)
	}
	if rec := env.do(t, http.MethodDelete, "/api/v1/destinations/"+id, viewerToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer удаляет: код %d", rec.Code)
	}
	if rec := env.do(t, http.MethodDelete, "/api/v1/destinations/"+id, operatorToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("удалить неиспользованное: код %d: %s", rec.Code, rec.Body)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM R_Destinations WHERE id = ?`,
		`SELECT COUNT(*) FROM S_Secrets WHERE owner_ref = ?`,
		`SELECT COUNT(*) FROM S_DestinationSpace WHERE destination_ref = ?`,
	} {
		if n := countRows(t, env, q, id); n != 0 {
			t.Fatalf("после удаления осталось: %s → %d", q, n)
		}
	}
	if rec := env.do(t, http.MethodDelete, "/api/v1/destinations/"+id, operatorToken, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("повторное удаление: код %d", rec.Code)
	}

	// dst-1 выбирает политика.
	if rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, policyBody("Классика", "0 3 * * *")); rec.Code != http.StatusCreated {
		t.Fatalf("политика: код %d: %s", rec.Code, rec.Body)
	}
	rec := env.do(t, http.MethodDelete, "/api/v1/destinations/dst-1", operatorToken, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Классика") {
		t.Fatalf("хранилище политики: код %d: %s", rec.Code, rec.Body)
	}
	// На dst-1 есть копия — каталог её помнит.
	seedPointUnderPolicy(t, env.db, "pol-x")
	rec = env.do(t, http.MethodDelete, "/api/v1/destinations/dst-1", operatorToken, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "копий: 1") {
		t.Fatalf("хранилище с копией: код %d: %s", rec.Code, rec.Body)
	}
}
