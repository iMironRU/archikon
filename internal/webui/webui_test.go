package webui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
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
	for _, path := range []string{
		"/app.js", "/styles.css", "/tokens.css", "/manifest.webmanifest", "/sw.js", "/icon.svg",
		"/js/core.js", "/js/shell.js", "/js/overview.js", "/js/bases.js", "/js/base.js",
	} {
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

// Токены дизайна подключены как есть (README дизайна, п. 1): копия в статике
// не расходится с docs/design/tokens.css.
func TestTokensMatchDesign(t *testing.T) {
	design, err := os.ReadFile("../../docs/design/tokens.css")
	if err != nil {
		t.Fatal(err)
	}
	served, err := files.ReadFile("static/tokens.css")
	if err != nil {
		t.Fatal(err)
	}
	norm := func(b []byte) string { return strings.ReplaceAll(string(b), "\r\n", "\n") }
	if norm(design) != norm(served) {
		t.Fatal("static/tokens.css разошёлся с docs/design/tokens.css — скопируйте заново")
	}
}

// Всё, что подключает оболочка, лежит в кэше service worker: иначе офлайн
// откроется наполовину.
func TestServiceWorkerCachesShellScripts(t *testing.T) {
	index, _ := files.ReadFile("static/index.html")
	sw, _ := files.ReadFile("static/sw.js")
	for _, m := range regexp.MustCompile(`(?:src|href)="(/[^"]+)"`).FindAllStringSubmatch(string(index), -1) {
		if !strings.Contains(string(sw), `"`+m[1]+`"`) {
			t.Errorf("%s подключён в index.html, но не кэшируется в sw.js", m[1])
		}
	}
}
