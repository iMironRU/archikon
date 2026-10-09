package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/plugins/sftp"
	"github.com/archikon/archikon/pkg/sdk"
)

// Живая проверка плагинов хранилищ против настоящих серверов (§9.1).
// Включается переменной ARCHIKON_LIVE_STORAGES — путь к JSON со списком
// подключений [{name, plugin_type, endpoint, credentials}]; без неё — пропуск.
// Файл с кредами держать вне git (var/*.local.json).
func TestLiveStorages(t *testing.T) {
	path := os.Getenv("ARCHIKON_LIVE_STORAGES")
	if path == "" {
		t.Skip("ARCHIKON_LIVE_STORAGES не задан — живая проверка хранилищ пропущена")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name        string          `json:"name"`
		PluginType  string          `json:"plugin_type"`
		Endpoint    json.RawMessage `json:"endpoint"`
		Credentials json.RawMessage `json:"credentials"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &cases); err != nil {
		t.Fatalf("разобрать %s: %v", path, err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			liveStorage(t, c.PluginType, c.Endpoint, c.Credentials)
		})
	}
}

func liveStorage(t *testing.T, pluginType string, endpoint, creds json.RawMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if err := ValidateEndpoint(pluginType, endpoint); err != nil {
		t.Fatalf("описание: %v", err)
	}
	pinned, fingerprint, err := PinHostKey(ctx, pluginType, endpoint)
	if err != nil {
		t.Fatalf("ключ сервера: %v", err)
	}
	if fingerprint != "" {
		t.Logf("ключ сервера: %s", fingerprint)
	}
	p, err := BuildStorage(pluginType, pinned)
	if err != nil {
		t.Fatalf("поднять плагин: %v", err)
	}

	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	prefix := "live-" + hex.EncodeToString(suffix) + "/"
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		keys, _ := p.List(ctx, prefix, creds)
		for _, k := range keys {
			_ = p.Delete(ctx, k, creds)
		}
	})

	free, total, err := p.CheckQuota(ctx, creds)
	if err != nil {
		t.Fatalf("место: %v", err)
	}
	t.Logf("место: свободно %d из %d", free, total)

	// Ключ с кириллицей и пробелом, тело — 8 МиБ потоком без Seek.
	key := prefix + "sources/src-1/Копия 2026-10-08 бух.bak"
	data := make([]byte, 8<<20)
	_, _ = rand.Read(data)
	n, err := p.Put(ctx, key, struct{ io.Reader }{bytes.NewReader(data)}, creds)
	if err != nil || n != int64(len(data)) {
		t.Fatalf("Put: n=%d err=%v", n, err)
	}

	// Перезаписи нет: второй Put отказывает, прежнее содержимое цело.
	if _, err := p.Put(ctx, key, strings.NewReader("чужое"), creds); err == nil {
		t.Fatal("второй Put по тому же ключу прошёл — перезапись")
	}
	if got := fetchAll(ctx, t, p, key, creds); !bytes.Equal(got, data) {
		t.Fatalf("Fetch: %d байт, содержимое не совпало", len(got))
	}

	// Частичное чтение — середина, хвост, за концом.
	for _, r := range []struct{ off, n int64 }{{1000, 5000}, {int64(len(data)) - 10, 100}, {int64(len(data)), 10}} {
		rc, err := p.FetchRange(ctx, key, r.off, r.n, creds)
		if err != nil {
			t.Fatalf("FetchRange(%d,%d): %v", r.off, r.n, err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		end := min(r.off+r.n, int64(len(data)))
		if err != nil || !bytes.Equal(got, data[r.off:end]) {
			t.Fatalf("FetchRange(%d,%d): %d байт, err=%v", r.off, r.n, len(got), err)
		}
	}
	// Ранний Close посреди чтения не ломает следующие вызовы.
	rc, err := p.Fetch(ctx, key, creds)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.CopyN(io.Discard, rc, 1<<20)
	rc.Close()

	// Оборванная запись не оставляет ключа.
	broken := prefix + "sources/src-1/оборванная.bak"
	if _, err := p.Put(ctx, broken, io.MultiReader(bytes.NewReader(data[:1<<20]), failingReader{}), creds); err == nil {
		t.Fatal("Put с упавшим источником прошёл")
	}
	if rc, err := p.Fetch(ctx, broken, creds); err == nil {
		rc.Close()
		t.Fatal("после оборванного Put ключ читается")
	}

	second := prefix + "selfbackup/archikon.selfbackup"
	if _, err := p.Put(ctx, second, strings.NewReader("самобэкап"), creds); err != nil {
		t.Fatalf("Put второго: %v", err)
	}
	for _, c := range []struct {
		prefix string
		want   []string
	}{
		{prefix, []string{second, key}},
		{prefix + "sources/s", []string{key}},
		{prefix + "selfbackup/", []string{second}},
		{prefix + "нет/", nil},
	} {
		got, err := p.List(ctx, c.prefix, creds)
		if err != nil {
			t.Fatalf("List(%q): %v", c.prefix, err)
		}
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Fatalf("List(%q) = %q, ожидалось %q", c.prefix, got, c.want)
		}
	}

	if ok, err := p.CheckIntegrity(ctx, key, int64(len(data)), creds); err != nil || !ok {
		t.Fatalf("CheckIntegrity верного размера: %v %v", ok, err)
	}
	if ok, err := p.CheckIntegrity(ctx, key, int64(len(data))+1, creds); err != nil || ok {
		t.Fatalf("CheckIntegrity неверного размера: %v %v", ok, err)
	}

	// Уборка недописанного (v1.22): на живом сервере проходит и не трогает
	// готовые ключи.
	if sweeper, ok := p.(sdk.PartialSweeper); ok {
		if _, err := sweeper.SweepPartials(ctx, prefix, creds); err != nil {
			t.Fatalf("SweepPartials: %v", err)
		}
		if got := fetchAll(ctx, t, p, key, creds); !bytes.Equal(got, data) {
			t.Fatal("уборка тронула готовый артефакт")
		}
	}

	if rc, err := p.Fetch(ctx, prefix+"нет.bak", creds); err == nil {
		rc.Close()
		t.Fatal("Fetch несуществующего ключа без ошибки")
	}
	for _, k := range []string{key, second} {
		if err := p.Delete(ctx, k, creds); err != nil {
			t.Fatalf("Delete(%s): %v", k, err)
		}
	}
	if err := p.Delete(ctx, key, creds); err != nil {
		t.Fatalf("повторный Delete: %v", err)
	}
	if got, err := p.List(ctx, prefix, creds); err != nil || len(got) != 0 {
		t.Fatalf("после удаления List = %q, %v", got, err)
	}

	// SFTP: чужой ключ сервера — отказ подключиться.
	if pluginType == sdk.StorageSFTP {
		var cfg map[string]any
		_ = json.Unmarshal(pinned, &cfg)
		cfg["host_key"] = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		wrong, _ := json.Marshal(cfg)
		p, err := BuildStorage(pluginType, wrong)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.List(ctx, prefix, creds); !errors.Is(err, sftp.ErrHostKeyMismatch) {
			t.Fatalf("чужой ключ сервера: получено %v, ожидался ErrHostKeyMismatch", err)
		}
	}
}

func fetchAll(ctx context.Context, t *testing.T, p sdk.StoragePlugin, key string, creds []byte) []byte {
	t.Helper()
	rc, err := p.Fetch(ctx, key, creds)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("Fetch: чтение: %v", err)
	}
	return got
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("источник упал") }
