package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Консоль проверяется на поддельном инстансе: настоящий для тестов не нужен,
// а поведение вывода и разбор ошибок — нужны.

func fakeServer(t *testing.T, routes map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Без токена инстанс отвечает 401 на всё, кроме /state — как настоящий.
		if r.URL.Path != "/api/v1/state" && r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "нужен токен доступа"})
			return
		}
		if body, ok := routes[r.URL.Path]; ok {
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "404 page not found"})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestStatusOutput(t *testing.T) {
	srv := fakeServer(t, map[string]any{
		"/api/v1/state": map[string]any{"mode": "NORMAL", "version": "0.1.35"},
		"/api/v1/sources": []map[string]any{
			{"native_id": "1", "name": "Колос", "status": "OK", "size_bytes": 2332090368,
				"configuration": map[string]any{"name": "Силуэт"}},
			{"native_id": "2", "name": "Прайм БП", "status": "DEGRADED"},
		},
		"/api/v1/destinations": []map[string]any{
			{"id": "d1", "name": "s3-nas", "plugin_type": "s3",
				"space": map[string]any{"free_bytes": 1493616604594, "total_bytes": 1717986918400}},
		},
		"/api/v1/settings/remote": map[string]any{"enabled": true, "allow": []string{"192.168.78.253"}, "listen": "0.0.0.0:8787"},
		"/api/v1/alerts":          []map[string]any{{"id": "a1", "class": "OPERATIONAL", "severity": "HIGH"}},
	})
	var out, errOut bytes.Buffer
	code := Run([]string{"status", "--url", srv.URL, "--token", "good"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("код %d, stderr: %s", code, errOut.String())
	}
	text := out.String()
	for _, want := range []string{"0.1.35", "работает", "Баз под защитой: 2 из 2", "из сети", "свободно"} {
		if !strings.Contains(text, want) {
			t.Fatalf("в выводе нет %q:\n%s", want, text)
		}
	}
}

func TestSourcesTable(t *testing.T) {
	srv := fakeServer(t, map[string]any{
		"/api/v1/sources": []map[string]any{
			{"native_id": "1", "name": "Колос", "status": "OK", "size_bytes": 1048576,
				"configuration": map[string]any{"name": "Силуэт", "version": "1.1"}, "coordinate": "/srv/bases/колос"},
			{"native_id": "2", "name": "Найдена", "status": "DISCOVERED"},
		},
	})
	var out, errOut bytes.Buffer
	if code := Run([]string{"sources", "--url", srv.URL, "--token", "good"}, &out, &errOut); code != 0 {
		t.Fatalf("код %d: %s", code, errOut.String())
	}
	text := out.String()
	if !strings.Contains(text, "Силуэт 1.1") || !strings.Contains(text, "1.00 МБ") {
		t.Fatalf("нет конфигурации или размера:\n%s", text)
	}
	if strings.Contains(text, "Найдена") {
		t.Fatal("без --all найденные базы показываться не должны")
	}

	out.Reset()
	if code := Run([]string{"sources", "--all", "--url", srv.URL, "--token", "good"}, &out, &errOut); code != 0 {
		t.Fatalf("--all: код %d", code)
	}
	if !strings.Contains(out.String(), "Найдена") {
		t.Fatalf("--all не показал найденную базу:\n%s", out.String())
	}
}

func TestAlertsAck(t *testing.T) {
	var acked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/alerts":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "a1", "severity": "HIGH", "source_name": "Колос", "type": "BACKUP_FAILED",
					"payload": map[string]any{"reason": "нет доступа к каталогу"}},
			})
		case "/api/v1/alerts/ack":
			var body struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			acked = body.IDs
			_ = json.NewEncoder(w).Encode(map[string]any{"acked": len(body.IDs), "already": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	if code := Run([]string{"alerts", "--ack-all", "--url", srv.URL}, &out, &errOut); code != 0 {
		t.Fatalf("код %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "нет доступа к каталогу") {
		t.Fatalf("причина не словами:\n%s", out.String())
	}
	if len(acked) != 1 || acked[0] != "a1" {
		t.Fatalf("подтверждение не отправлено: %v", acked)
	}
}

func TestUnauthorizedMessage(t *testing.T) {
	srv := fakeServer(t, map[string]any{})
	var out, errOut bytes.Buffer
	code := Run([]string{"tasks", "--url", srv.URL}, &out, &errOut)
	if code != 1 {
		t.Fatalf("ожидался код 1, получен %d", code)
	}
	if !strings.Contains(errOut.String(), "archikon login") {
		t.Fatalf("нет подсказки про токен: %s", errOut.String())
	}
}

func TestHumanBytesAndAge(t *testing.T) {
	cases := map[int64]string{
		512:           "512 Б",
		1024:          "1.00 КБ",
		2332090368:    "2.17 ГБ",
		1717986918400: "1.56 ТБ",
	}
	for in, want := range cases {
		if got := humanBytes(in); got != want {
			t.Errorf("humanBytes(%d) = %q, ожидалось %q", in, got, want)
		}
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.Local)
	if got := humanAge(now.Add(-3*time.Minute), now); got != "3 мин назад" {
		t.Errorf("возраст: %q", got)
	}
	if got := humanAge(now.Add(-30*time.Hour), now); got != "1 дн назад" {
		t.Errorf("возраст: %q", got)
	}
}

func TestTableAlignment(t *testing.T) {
	got := table([]string{"Имя", "Размер"}, [][]string{{"Колос", "2.17 ГБ"}, {"Прайм ЗУП", "1.00 МБ"}})
	lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("строк %d, ожидалось 4:\n%s", len(lines), got)
	}
	if !strings.HasPrefix(lines[2], "Колос") || !strings.Contains(lines[2], "2.17 ГБ") {
		t.Fatalf("таблица разъехалась:\n%s", got)
	}
}
