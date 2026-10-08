package yadisk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "y0_секретный-токен"

// fakeDisk — Яндекс Диск в памяти: REST API, адреса заливки и скачивания.
// Пути — как в API: «disk:/Папка/файл». Корни disk:/ и app:/ есть всегда.
type fakeDisk struct {
	t   *testing.T
	srv *httptest.Server

	mu     sync.Mutex
	files  map[string][]byte
	dirs   map[string]bool
	links  map[string]string // id ссылки → путь
	nextID int

	pageLimit  int             // потолок limit листинга: проверка постраничного обхода
	rangeOK    bool            // ссылка скачивания понимает Range
	uploadCode int             // чем ответить на заливку; 0 — 201
	hidden     map[string]bool // GET resources их не видит: файл появился «между» запросами
	total      int64
	used       int64

	// Наблюдения.
	mkdirs     []string
	chunked    []bool // по заливкам: пришла ли chunked
	pagedLists int    // запросов листинга со смещением > 0
	ranged     int    // скачиваний с исполненным Range
	permanent  []string
}

func newFakeDisk(t *testing.T) *fakeDisk {
	t.Helper()
	f := &fakeDisk{
		t: t, files: map[string][]byte{}, dirs: map[string]bool{},
		links: map[string]string{}, hidden: map[string]bool{},
		rangeOK: true, total: 10 << 30, used: 1 << 30,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDisk) isDir(p string) bool { return p == "disk:/" || p == "app:/" || f.dirs[p] }

func parentOf(p string) string {
	d := p[:strings.LastIndex(p, "/")]
	if strings.HasSuffix(d, ":") {
		d += "/"
	}
	return d
}

func nameOf(p string) string { return p[strings.LastIndex(p, "/")+1:] }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func apiErr(w http.ResponseWriter, code int, name, desc string) {
	writeJSON(w, code, map[string]string{"error": name, "description": desc, "message": desc})
}

func (f *fakeDisk) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if id, ok := strings.CutPrefix(r.URL.Path, "/upload/"); ok {
		f.upload(w, r, id)
		return
	}
	if r.Header.Get("Authorization") != "OAuth "+testToken {
		apiErr(w, http.StatusUnauthorized, "UnauthorizedError", "Не авторизован.")
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/download/"); ok {
		f.download(w, r, id)
		return
	}
	q := r.URL.Query()
	p := q.Get("path")
	switch r.URL.Path {
	case "/v1/disk":
		writeJSON(w, http.StatusOK, map[string]int64{"total_space": f.total, "used_space": f.used, "trash_size": 0})
	case "/v1/disk/resources":
		switch r.Method {
		case http.MethodGet:
			f.get(w, p, q)
		case http.MethodPut:
			switch {
			case f.files[p] != nil || f.isDir(p):
				apiErr(w, http.StatusConflict, "DiskPathPointsToExistentDirectoryError", "По указанному пути уже существует папка с таким именем.")
			case !f.isDir(parentOf(p)):
				apiErr(w, http.StatusConflict, "DiskPathDoesntExistsError", "Указанного пути не существует.")
			default:
				f.dirs[p] = true
				f.mkdirs = append(f.mkdirs, p)
				writeJSON(w, http.StatusCreated, map[string]any{"href": "x", "method": "GET", "templated": false})
			}
		case http.MethodDelete:
			f.permanent = append(f.permanent, q.Get("permanently"))
			switch {
			case f.files[p] != nil:
				delete(f.files, p)
				w.WriteHeader(http.StatusNoContent)
			case f.dirs[p]:
				for k := range f.files {
					if strings.HasPrefix(k, p+"/") {
						delete(f.files, k)
					}
				}
				for k := range f.dirs {
					if k == p || strings.HasPrefix(k, p+"/") {
						delete(f.dirs, k)
					}
				}
				writeJSON(w, http.StatusAccepted, map[string]any{"href": "x", "method": "GET", "templated": false})
			default:
				apiErr(w, http.StatusNotFound, "DiskNotFoundError", "Не удалось найти запрошенный ресурс.")
			}
		}
	case "/v1/disk/resources/upload":
		if q.Get("overwrite") != "false" {
			f.t.Errorf("ссылка на заливку без overwrite=false: %q", q.Get("overwrite"))
		}
		switch {
		case f.files[p] != nil || f.isDir(p):
			apiErr(w, http.StatusConflict, "DiskResourceAlreadyExistsError", "Ресурс уже существует.")
		case !f.isDir(parentOf(p)):
			apiErr(w, http.StatusConflict, "DiskPathDoesntExistsError", "Указанного пути не существует.")
		default:
			writeJSON(w, http.StatusOK, map[string]any{"href": f.newLink("/upload/", p), "method": "PUT", "templated": false})
		}
	case "/v1/disk/resources/download":
		if f.files[p] == nil {
			apiErr(w, http.StatusNotFound, "DiskNotFoundError", "Не удалось найти запрошенный ресурс.")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"href": f.newLink("/download/", p), "method": "GET", "templated": false})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeDisk) newLink(kind, p string) string {
	f.nextID++
	id := strconv.Itoa(f.nextID)
	f.links[id] = p
	return f.srv.URL + kind + id
}

func (f *fakeDisk) get(w http.ResponseWriter, p string, q url.Values) {
	if f.hidden[p] {
		apiErr(w, http.StatusNotFound, "DiskNotFoundError", "Не удалось найти запрошенный ресурс.")
		return
	}
	if b := f.files[p]; b != nil {
		writeJSON(w, http.StatusOK, map[string]any{"name": nameOf(p), "path": p, "type": "file", "size": len(b)})
		return
	}
	if !f.isDir(p) {
		apiErr(w, http.StatusNotFound, "DiskNotFoundError", "Не удалось найти запрошенный ресурс.")
		return
	}
	type item struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Type string `json:"type"`
		Size int64  `json:"size,omitempty"`
	}
	var items []item
	for k, b := range f.files {
		if parentOf(k) == p {
			items = append(items, item{nameOf(k), k, "file", int64(len(b))})
		}
	}
	for k := range f.dirs {
		if parentOf(k) == p {
			items = append(items, item{nameOf(k), k, "dir", 0})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	limit, offset := 20, 0
	if v, err := strconv.Atoi(q.Get("limit")); err == nil {
		limit = v
	}
	if f.pageLimit > 0 && limit > f.pageLimit {
		limit = f.pageLimit
	}
	if v, err := strconv.Atoi(q.Get("offset")); err == nil {
		offset = v
	}
	if offset > 0 {
		f.pagedLists++
	}
	total := len(items)
	page := items[min(offset, total):min(offset+limit, total)]
	writeJSON(w, http.StatusOK, map[string]any{
		"name": nameOf(p), "path": p, "type": "dir",
		"_embedded": map[string]any{"items": page, "total": total, "limit": limit, "offset": offset, "path": p},
	})
}

func (f *fakeDisk) upload(w http.ResponseWriter, r *http.Request, id string) {
	// Токен адресу заливки не нужен — и уходить туда не должен.
	if r.Header.Get("Authorization") != "" {
		f.t.Error("токен ушёл на адрес заливки")
	}
	p, ok := f.links[id]
	if !ok || r.Method != http.MethodPut {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.chunked = append(f.chunked, r.ContentLength < 0)
	code := f.uploadCode
	if code == 0 {
		code = http.StatusCreated
	}
	if code/100 != 2 {
		apiErr(w, code, "InsufficientStorageError", "Недостаточно свободного места.")
		return
	}
	if body == nil {
		body = []byte{}
	}
	f.files[p] = body
	w.WriteHeader(code)
}

func (f *fakeDisk) download(w http.ResponseWriter, r *http.Request, id string) {
	p, ok := f.links[id]
	if !ok || f.files[p] == nil {
		http.NotFound(w, r)
		return
	}
	if !f.rangeOK {
		r.Header.Del("Range")
	} else if r.Header.Get("Range") != "" {
		f.ranged++
	}
	http.ServeContent(w, r, nameOf(p), time.Time{}, bytes.NewReader(f.files[p]))
}

// locked — доступ теста к состоянию фейка: обработчики крутятся в своих
// горутинах.
func (f *fakeDisk) locked(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeDisk) has(p string) (ok bool) {
	f.locked(func() { ok = f.files[p] != nil })
	return ok
}

func newTestPlugin(t *testing.T, f *fakeDisk, cfg map[string]any) *Plugin {
	t.Helper()
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfg["api_url"] = f.srv.URL
	if _, ok := cfg["path"]; !ok {
		cfg["path"] = "disk:/Архикон/копии"
	}
	raw, _ := json.Marshal(cfg)
	p, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func creds(token string) []byte {
	raw, _ := json.Marshal(Credentials{Token: token})
	return raw
}

var good = creds(testToken)

func put(t *testing.T, p *Plugin, key, body string) {
	t.Helper()
	n, err := p.Put(context.Background(), key, io.MultiReader(strings.NewReader(body)), good)
	if err != nil {
		t.Fatalf("Put(%s): %v", key, err)
	}
	if n != int64(len(body)) {
		t.Fatalf("Put(%s): записано %d из %d", key, n, len(body))
	}
}

func readAll(t *testing.T, rc io.ReadCloser) string {
	t.Helper()
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestConfigValidation(t *testing.T) {
	bad := map[string]string{
		"не JSON":           `{`,
		"без схемы":         `{"path":"/Archikon"}`,
		"без слеша":         `{"path":"disk:Archikon"}`,
		"чужая схема":       `{"path":"ftp:/Archikon"}`,
		"папка наружу":      `{"path":"disk:/../x"}`,
		"не канон":          `{"path":"disk:/a//b"}`,
		"обратный слеш":     `{"path":"disk:/a\\b"}`,
		"API не адрес":      `{"api_url":"cloud-api.yandex.net"}`,
		"API чужая схема":   `{"api_url":"ftp://cloud-api.yandex.net"}`,
		"квота отрицатель.": `{"quota_bytes":-1}`,
	}
	for name, raw := range bad {
		if _, err := New(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: описание принято", name)
		}
	}

	p, err := New(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.diskPath("") != "disk:/Archikon" || p.api.String() != "https://cloud-api.yandex.net" {
		t.Fatalf("умолчания: %s %s", p.diskPath(""), p.api)
	}
	p, err = New(json.RawMessage(`{"path":"app:/archikon/","api_url":"https://cloud-api.yandex.net/"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.diskPath("sources/a.bin"); got != "app:/archikon/sources/a.bin" {
		t.Fatalf("папка приложения: %s", got)
	}
	p, err = New(json.RawMessage(`{"path":"disk:/"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.diskPath("a.bin"); got != "disk:/a.bin" {
		t.Fatalf("корень Диска: %s", got)
	}
}

// Ключ не нормализуется, а отвергается: переписав его молча, плагин положил
// бы артефакт не туда, где его записал в каталоге ядро.
func TestNonCanonicalKeysRejected(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	for _, key := range []string{"", "/abs", "a/../b", "../x", "..", "a//b", `a\b`, "a/./b", "a/", "x\x00y"} {
		if _, err := p.objectPath(key); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("ключ %q принят", key)
		}
		if _, err := p.Put(context.Background(), key, strings.NewReader("x"), good); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Put с ключом %q: %v", key, err)
		}
	}
	if got, err := p.objectPath("sources/src-1/point.bin"); err != nil || got != "disk:/Архикон/копии/sources/src-1/point.bin" {
		t.Fatalf("канонический ключ: %q %v", got, err)
	}
	f.locked(func() {
		if len(f.files) != 0 || len(f.mkdirs) != 0 {
			t.Error("недопустимый ключ дошёл до Диска")
		}
	})
	if _, err := p.List(context.Background(), "a/../", good); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("префикс с .. принят: %v", err)
	}
}

func TestNoCredsIsClearError(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	for _, c := range [][]byte{nil, []byte(`{}`), []byte(`{"token":"  "}`)} {
		if _, err := p.Put(context.Background(), "k", strings.NewReader("x"), c); !errors.Is(err, ErrNoCreds) {
			t.Fatalf("заливка без токена (%s): %v", c, err)
		}
	}
	_, _, err := p.CheckQuota(context.Background(), []byte(`{"token":"y0_утечка`))
	if err == nil || strings.Contains(err.Error(), "утечка") {
		t.Fatalf("битые креды: %v", err)
	}
}

// Неверный токен — понятная ошибка, и ни в одной ошибке нет самого токена.
func TestWrongTokenIsError(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	bad := creds("y0_чужой-токен")
	ctx := context.Background()

	_, _, err := p.CheckQuota(ctx, bad)
	if err == nil || !strings.Contains(err.Error(), "токен Яндекс Диска не подходит или истёк") {
		t.Fatalf("проверка доступа с чужим токеном: %v", err)
	}
	errs := []error{err}
	_, err = p.Put(ctx, "a.bin", strings.NewReader("x"), bad)
	errs = append(errs, err)
	_, err = p.Fetch(ctx, "a.bin", bad)
	errs = append(errs, err)
	_, err = p.List(ctx, "", bad)
	errs = append(errs, err)
	errs = append(errs, p.Delete(ctx, "a.bin", bad))
	_, err = p.CheckIntegrity(ctx, "a.bin", 1, bad)
	errs = append(errs, err)
	for i, err := range errs {
		if err == nil {
			t.Fatalf("вызов %d с чужим токеном прошёл", i)
		}
		if strings.Contains(err.Error(), "чужой-токен") || strings.Contains(err.Error(), testToken) {
			t.Fatalf("токен в ошибке: %v", err)
		}
	}
}

func TestPutFetchRoundTrip(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	ctx := context.Background()
	const key = "sources/src-1/Бухгалтерия_20260714_0300_a1b2.bin"
	const body = "содержимое копии"

	put(t, p, key, body)
	if !f.has("disk:/Архикон/копии/" + key) {
		t.Fatal("файла нет на Диске")
	}
	var chunked []bool
	var mkdirs []string
	f.locked(func() { chunked, mkdirs = slices.Clone(f.chunked), slices.Clone(f.mkdirs) })
	// Поток неизвестной длины уходит chunked.
	if len(chunked) != 1 || !chunked[0] {
		t.Fatalf("поток неизвестной длины: chunked=%v", chunked)
	}
	// Папки созданы сверху вниз, начиная с базовой.
	want := []string{"disk:/Архикон", "disk:/Архикон/копии", "disk:/Архикон/копии/sources", "disk:/Архикон/копии/sources/src-1"}
	if !slices.Equal(mkdirs, want) {
		t.Fatalf("созданы папки %v, ожидались %v", mkdirs, want)
	}

	rc, err := p.Fetch(ctx, key, good)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, rc); got != body {
		t.Fatalf("прочитано %q, ожидалось %q", got, body)
	}

	// Вторая заливка рядом: существующие папки не мешают (409 — норма).
	put(t, p, "sources/src-1/meta.yml", "yml")
	f.locked(func() { mkdirs = slices.Clone(f.mkdirs) })
	if len(mkdirs) != 4 {
		t.Fatalf("лишние папки: %v", mkdirs)
	}
}

// Длина, которую можно узнать не читая, уходит в Content-Length.
func TestPutKnownLength(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	ctx := context.Background()

	if n, err := p.Put(ctx, "a.bin", strings.NewReader("12345"), good); err != nil || n != 5 {
		t.Fatalf("строка: %d %v", n, err)
	}
	if n, err := p.Put(ctx, "empty.bin", bytes.NewReader(nil), good); err != nil || n != 0 {
		t.Fatalf("пустой файл: %d %v", n, err)
	}

	src := filepath.Join(t.TempDir(), "point.bin")
	if err := os.WriteFile(src, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Seek(4, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if n, err := p.Put(ctx, "file.bin", file, good); err != nil || n != 6 {
		t.Fatalf("файл с позиции 4: %d %v", n, err)
	}
	var chunked []bool
	var written []byte
	f.locked(func() {
		chunked, written = slices.Clone(f.chunked), f.files["disk:/Архикон/копии/file.bin"]
	})
	if !slices.Equal(chunked, []bool{false, false, false}) {
		t.Fatalf("известная длина ушла chunked: %v", chunked)
	}
	if string(written) != "456789" {
		t.Fatalf("файл записан с не той позиции: %q", written)
	}
	if ok, err := p.CheckIntegrity(ctx, "empty.bin", 0, good); err != nil || !ok {
		t.Fatalf("пустой файл: %v %v", ok, err)
	}
}

func TestBodySize(t *testing.T) {
	br := bytes.NewReader([]byte("abcdef"))
	_, _ = br.Read(make([]byte, 2))
	cases := map[string]struct {
		r    io.Reader
		want int64
	}{
		"строка":        {strings.NewReader("abc"), 3},
		"начатый буфер": {br, 4},
		"поток":         {io.MultiReader(strings.NewReader("abc")), -1},
	}
	for name, c := range cases {
		if got, err := bodySize(c.r); err != nil || got != c.want {
			t.Fatalf("%s: %d %v, ожидалось %d", name, got, err, c.want)
		}
	}
	if b, _ := io.ReadAll(br); string(b) != "cdef" {
		t.Fatalf("замер длины сдвинул поток: %q", b)
	}
}

// Перезапись запрещена (naming §4): под существующим ключом может лежать
// чужая живая точка.
func TestPutRefusesOverwrite(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	ctx := context.Background()
	const key = "sources/src-1/a.bin"
	put(t, p, key, "первая")

	if _, err := p.Put(ctx, key, strings.NewReader("вторая"), good); !errors.Is(err, ErrExists) {
		t.Fatalf("ожидался ErrExists, получено %v", err)
	}
	// Файл появился между проверкой и заливкой: Диск сам откажет (409 на
	// ссылку с overwrite=false).
	f.locked(func() { f.hidden["disk:/Архикон/копии/"+key] = true })
	if _, err := p.Put(ctx, key, strings.NewReader("третья"), good); !errors.Is(err, ErrExists) {
		t.Fatalf("гонка: ожидался ErrExists, получено %v", err)
	}
	rc, err := p.Fetch(ctx, key, good)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, rc); got != "первая" {
		t.Fatalf("артефакт затёрт: %q", got)
	}
}

func TestPutUploadStatuses(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	ctx := context.Background()

	f.locked(func() { f.uploadCode = http.StatusAccepted })
	if _, err := p.Put(ctx, "accepted.bin", strings.NewReader("x"), good); err != nil {
		t.Fatalf("202 — тоже успех: %v", err)
	}
	f.locked(func() { f.uploadCode = http.StatusInsufficientStorage })
	_, err := p.Put(ctx, "full.bin", strings.NewReader("x"), good)
	if err == nil || !strings.Contains(err.Error(), "нет места") || errors.Is(err, ErrExists) {
		t.Fatalf("Диск полон: %v", err)
	}
	if strings.Contains(err.Error(), "/upload/") {
		t.Fatalf("подписанный адрес заливки в ошибке: %v", err)
	}
}

func TestPutRespectsContext(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Put(ctx, "a.bin", strings.NewReader("x"), good); !errors.Is(err, context.Canceled) {
		t.Fatalf("отменённая заливка: %v", err)
	}
}

func TestFetchMissing(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	if _, err := p.Fetch(context.Background(), "nope.bin", good); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ожидался ErrNotFound, получено %v", err)
	}
	if _, err := p.FetchRange(context.Background(), "nope.bin", 0, 1, good); !errors.Is(err, ErrNotFound) {
		t.Fatalf("диапазон: ожидался ErrNotFound, получено %v", err)
	}
}

func TestFetchRange(t *testing.T) {
	const body = "0123456789abcdefghij"
	for _, rangeOK := range []bool{true, false} {
		t.Run(fmt.Sprintf("range=%v", rangeOK), func(t *testing.T) {
			f := newFakeDisk(t)
			f.locked(func() { f.rangeOK = rangeOK })
			p := newTestPlugin(t, f, nil)
			ctx := context.Background()
			put(t, p, "a.bin", body)

			for _, c := range []struct {
				offset, length int64
				want           string
			}{
				{0, 3, "012"},
				{10, 5, "abcde"},
				{18, 100, "ij"}, // хвост короче запрошенного
			} {
				rc, err := p.FetchRange(ctx, "a.bin", c.offset, c.length, good)
				if err != nil {
					t.Fatalf("%d+%d: %v", c.offset, c.length, err)
				}
				if got := readAll(t, rc); got != c.want {
					t.Fatalf("%d+%d: %q, ожидалось %q", c.offset, c.length, got, c.want)
				}
			}
			var ranged int
			f.locked(func() { ranged = f.ranged })
			if rangeOK && ranged != 3 {
				t.Fatalf("Range исполнен %d раз из 3", ranged)
			}
			if _, err := p.FetchRange(ctx, "a.bin", 100, 1, good); err == nil {
				t.Fatal("смещение за концом файла принято")
			}
			for _, bad := range [][2]int64{{-1, 1}, {0, 0}, {0, -5}} {
				if _, err := p.FetchRange(ctx, "a.bin", bad[0], bad[1], good); !errors.Is(err, ErrInvalidKey) {
					t.Fatalf("диапазон %v принят: %v", bad, err)
				}
			}
		})
	}
}

func TestList(t *testing.T) {
	f := newFakeDisk(t)
	f.locked(func() { f.pageLimit = 2 }) // каждая папка — несколько страниц
	p := newTestPlugin(t, f, nil)
	ctx := context.Background()

	if keys, err := p.List(ctx, "", good); err != nil || len(keys) != 0 {
		t.Fatalf("базовой папки ещё нет — пустой список: %v %v", keys, err)
	}

	all := []string{
		"meta.bin",
		"sources/a/1.bin", "sources/a/2.bin", "sources/a/3.bin", "sources/a/4.bin", "sources/a/5.bin",
		"sources/ab/x.bin",
		"sources/b/1.bin",
		"sources/b/deep/y.bin",
	}
	for _, k := range slices.Backward(all) {
		put(t, p, k, k)
	}
	// Файл рядом с базовой папкой, но вне её — не наш.
	f.locked(func() { f.files["disk:/Архикон/чужое.bin"] = []byte("x") })

	cases := map[string][]string{
		"":             all,
		"sources/":     all[1:],
		"sources/a":    all[1:7], // строковый префикс: и a/, и ab/
		"sources/a/":   all[1:6],
		"sources/a/3":  {"sources/a/3.bin"},
		"sources/b/":   {"sources/b/1.bin", "sources/b/deep/y.bin"},
		"me":           {"meta.bin"},
		"sources/zz/":  nil,
		"nope/":        nil,
		"meta.bin/":    nil, // «папка» — на самом деле файл
		"sources/a/9x": nil,
	}
	for prefix, want := range cases {
		got, err := p.List(ctx, prefix, good)
		if err != nil {
			t.Fatalf("List(%q): %v", prefix, err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("List(%q) = %v, ожидалось %v", prefix, got, want)
		}
	}
	var paged int
	f.locked(func() { paged = f.pagedLists })
	if paged == 0 {
		t.Fatal("постраничный обход не понадобился — проверка ничего не проверила")
	}
}

func TestDeleteIdempotent(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	ctx := context.Background()
	const key = "sources/src-1/a.bin"
	put(t, p, key, "x")

	if err := p.Delete(ctx, key, good); err != nil {
		t.Fatal(err)
	}
	if f.has("disk:/Архикон/копии/" + key) {
		t.Fatal("файл не удалён")
	}
	if err := p.Delete(ctx, key, good); err != nil {
		t.Fatalf("повторное удаление — не идемпотентно: %v", err)
	}
	if _, err := p.Fetch(ctx, key, good); !errors.Is(err, ErrNotFound) {
		t.Fatalf("удалённый ключ читается: %v", err)
	}
	// Мимо Корзины: иначе удалённое продолжало бы занимать место.
	var permanent []string
	f.locked(func() { permanent = slices.Clone(f.permanent) })
	if len(permanent) != 2 {
		t.Fatalf("удалений дошло %d из 2", len(permanent))
	}
	for _, v := range permanent {
		if v != "true" {
			t.Fatalf("удаление в Корзину: permanently=%q", v)
		}
	}
}

func TestCheckIntegrity(t *testing.T) {
	f := newFakeDisk(t)
	p := newTestPlugin(t, f, nil)
	ctx := context.Background()
	put(t, p, "sources/a.bin", "12345")

	if ok, err := p.CheckIntegrity(ctx, "sources/a.bin", 5, good); err != nil || !ok {
		t.Fatalf("целый файл: %v %v", ok, err)
	}
	if ok, err := p.CheckIntegrity(ctx, "sources/a.bin", 4, good); err != nil || ok {
		t.Fatalf("другой размер не замечен: %v %v", ok, err)
	}
	if ok, err := p.CheckIntegrity(ctx, "sources/b.bin", 5, good); err != nil || ok {
		t.Fatalf("отсутствующий файл: %v %v", ok, err)
	}
	// Папка под ключом — не артефакт.
	if ok, err := p.CheckIntegrity(ctx, "sources", 0, good); err != nil || ok {
		t.Fatalf("папка прошла shallow-проверку: %v %v", ok, err)
	}
}

func TestCheckQuota(t *testing.T) {
	ctx := context.Background()

	f := newFakeDisk(t)
	f.locked(func() { f.total, f.used = 1000, 300 })
	p := newTestPlugin(t, f, nil)
	if free, total, err := p.CheckQuota(ctx, good); err != nil || free != 700 || total != 1000 {
		t.Fatalf("весь Диск: %d из %d (%v)", free, total, err)
	}
	f.locked(func() { f.used = 1200 }) // занято больше, чем есть (истёкшая подписка)
	if free, _, err := p.CheckQuota(ctx, good); err != nil || free != 0 {
		t.Fatalf("переполненный Диск: %d (%v)", free, err)
	}

	f = newFakeDisk(t)
	f.locked(func() { f.total, f.used = 1<<30, 0 })
	p = newTestPlugin(t, f, map[string]any{"quota_bytes": 100})
	if free, total, err := p.CheckQuota(ctx, good); err != nil || free != 100 || total != 100 {
		t.Fatalf("пустая квота: %d из %d (%v)", free, total, err)
	}
	put(t, p, "sources/a/1.bin", strings.Repeat("x", 20))
	put(t, p, "sources/b/1.bin", strings.Repeat("y", 10))
	f.locked(func() { f.files["disk:/Архикон/чужое.bin"] = make([]byte, 50) }) // вне базовой папки — не в счёт
	if free, total, err := p.CheckQuota(ctx, good); err != nil || free != 70 || total != 100 {
		t.Fatalf("квота: %d из %d (%v)", free, total, err)
	}
	put(t, p, "sources/c.bin", strings.Repeat("z", 90))
	if free, _, err := p.CheckQuota(ctx, good); err != nil || free != 0 {
		t.Fatalf("квота превышена: %d (%v)", free, err)
	}

	// Своя квота не создаёт места, которого на Диске нет.
	f = newFakeDisk(t)
	f.locked(func() { f.total, f.used = 1000, 960 })
	p = newTestPlugin(t, f, map[string]any{"quota_bytes": 500})
	if free, total, err := p.CheckQuota(ctx, good); err != nil || free != 40 || total != 500 {
		t.Fatalf("квота больше свободного: %d из %d (%v)", free, total, err)
	}
}

func TestTokenAllowed(t *testing.T) {
	p, err := New(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"https://downloader.disk.yandex.ru/disk/abc": true,
		"https://s123.storage.yandex.net/x":          true,
		"https://cloud-api.yandex.net/v1/disk":       true,
		"http://downloader.disk.yandex.ru/disk/abc":  false,
		"https://yandex.ru.evil.example/x":           false,
		"https://evil.example/x":                     false,
	}
	for raw, want := range cases {
		u, _ := url.Parse(raw)
		if got := p.tokenAllowed(u); got != want {
			t.Fatalf("%s: %v, ожидалось %v", raw, got, want)
		}
	}
}

func TestManifestIsHonest(t *testing.T) {
	m := (&Plugin{}).Manifest()
	if m.PluginType != "yandex_disk" || !m.SupportsStreaming || !m.SupportsRangeRead {
		t.Fatalf("манифест: %+v", m)
	}
	// Токен с правом записи удаляет файлы — это не WORM (§9.2).
	if m.IsImmutable || m.SupportsResume {
		t.Fatalf("манифест обещает лишнее: %+v", m)
	}
}
