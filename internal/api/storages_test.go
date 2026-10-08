package api

import (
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
