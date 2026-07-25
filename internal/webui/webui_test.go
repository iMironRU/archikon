package webui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestServesShell(t *testing.T) {
	rec := get(t, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d", rec.Code)
	}
	body, _ := io.ReadAll(rec.Body)
	if !strings.Contains(string(body), "Архикон") {
		t.Fatal("оболочка не содержит названия")
	}
}

func TestServesAssets(t *testing.T) {
	for _, path := range []string{"/app.js", "/styles.css", "/manifest.webmanifest", "/sw.js", "/icon.svg"} {
		if rec := get(t, path); rec.Code != http.StatusOK {
			t.Fatalf("%s: код %d", path, rec.Code)
		}
	}
}

// Маршрут приложения (без расширения) отдаёт оболочку — роутер разберётся сам.
func TestSPARouteFallsBackToShell(t *testing.T) {
	rec := get(t, "/catalog")
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d", rec.Code)
	}
	body, _ := io.ReadAll(rec.Body)
	if !strings.Contains(string(body), "<title>Архикон</title>") {
		t.Fatal("маршрут приложения не отдал оболочку")
	}
}

// Запрошенный файл, которого нет, — честный 404, а не HTML вместо картинки.
func TestMissingAssetIs404(t *testing.T) {
	if rec := get(t, "/нет-такого.png"); rec.Code != http.StatusNotFound {
		t.Fatalf("код %d, ожидался 404", rec.Code)
	}
}
