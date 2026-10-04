package s3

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

	"github.com/archikon/archikon/internal/throttle"
)

func TestConfigValidation(t *testing.T) {
	bad := map[string]string{
		"нет бакета":        `{"endpoint":"https://s3.example.ru"}`,
		"нет адреса":        `{"bucket":"b"}`,
		"не адрес":          `{"endpoint":"s3.example.ru","bucket":"b"}`,
		"чужая схема":       `{"endpoint":"ftp://s3.example.ru","bucket":"b"}`,
		"префикс наружу":    `{"endpoint":"https://s3.example.ru","bucket":"b","prefix":"../x"}`,
		"часть меньше 5 МБ": `{"endpoint":"https://s3.example.ru","bucket":"b","part_size_mb":1}`,
	}
	for name, raw := range bad {
		if _, err := New(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: описание принято", name)
		}
	}
	p, err := New(json.RawMessage(`{"endpoint":"https://s3.example.ru","bucket":"b","prefix":"/archikon/"}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.prefix != "archikon/" || p.host != "s3.example.ru" || !p.secure {
		t.Fatalf("разобрано как %+v", p)
	}
}

// Ключ не нормализуется, а отвергается: переписав его молча, плагин положил
// бы артефакт не туда, где его записал в каталоге ядро.
func TestNonCanonicalKeysRejected(t *testing.T) {
	p, _ := New(json.RawMessage(`{"endpoint":"https://s3.example.ru","bucket":"b"}`))
	for _, key := range []string{"", "/abs", "a/../b", "../x", "a//b", `a\b`, "a/./b"} {
		if _, err := p.objectKey(key); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("ключ %q принят", key)
		}
	}
	if got, err := p.objectKey("sources/src-1/point.bin"); err != nil || got != "sources/src-1/point.bin" {
		t.Fatalf("канонический ключ: %q %v", got, err)
	}
}

func TestNoCredsIsClearError(t *testing.T) {
	p, _ := New(json.RawMessage(`{"endpoint":"https://s3.example.ru","bucket":"b"}`))
	if _, err := p.Put(context.Background(), "k", strings.NewReader("x"), nil); !errors.Is(err, ErrNoCreds) {
		t.Fatalf("заливка без ключей: %v", err)
	}
}

func TestManifestIsHonest(t *testing.T) {
	m := (&Plugin{}).Manifest()
	if !m.SupportsStreaming || !m.SupportsRangeRead {
		t.Fatalf("манифест: %+v", m)
	}
	// Versioning без Object Lock — не WORM (§9.2); пока lock не проверяется,
	// объявлять immutable — значит разрешить ядру не удалять и не бояться.
	if m.IsImmutable {
		t.Fatal("S3 без проверенного Object Lock объявлен immutable")
	}
}

// Живой прогон ограничения скорости: 4 МБ при 8 Мбит/с (1 МБ/с) идут не
// быстрее ~4 секунд, а те же 4 МБ без ограничения — заметно быстрее.
func TestLiveThrottledUpload(t *testing.T) {
	endpoint := os.Getenv("ARCHIKON_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("живой прогон: ARCHIKON_S3_ENDPOINT, _BUCKET, _KEY, _SECRET")
	}
	ctx := context.Background()
	runID := make([]byte, 4)
	_, _ = rand.Read(runID)
	raw, _ := json.Marshal(map[string]any{
		"endpoint": endpoint, "bucket": os.Getenv("ARCHIKON_S3_BUCKET"),
		"prefix": "archikon-throttle-" + hex.EncodeToString(runID), "part_size_mb": 5,
	})
	p, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	creds, _ := json.Marshal(Credentials{AccessKeyID: os.Getenv("ARCHIKON_S3_KEY"), SecretAccessKey: os.Getenv("ARCHIKON_S3_SECRET")})
	t.Cleanup(func() {
		keys, _ := p.List(context.Background(), "", creds)
		for _, k := range keys {
			_ = p.Delete(context.Background(), k, creds)
		}
	})

	payload := make([]byte, 4<<20)
	_, _ = rand.Read(payload)

	start := time.Now()
	if _, err := p.Put(ctx, "free.bin", bytes.NewReader(payload), creds); err != nil {
		t.Fatal(err)
	}
	free := time.Since(start)

	limited := throttle.Wrap(p, throttle.FromBitsPerSecond(8_000_000))
	start = time.Now()
	if _, err := limited.Put(ctx, "limited.bin", bytes.NewReader(payload), creds); err != nil {
		t.Fatal(err)
	}
	slow := time.Since(start)
	t.Logf("4 МБ: без ограничения %s, при 8 Мбит/с %s", free.Round(time.Millisecond), slow.Round(time.Millisecond))
	if slow < 3500*time.Millisecond {
		t.Fatalf("ограничение 8 Мбит/с не удержало скорость: 4 МБ за %s", slow)
	}
	if ok, err := p.CheckIntegrity(ctx, "limited.bin", int64(len(payload)), creds); err != nil || !ok {
		t.Fatalf("медленная заливка дошла не целиком: %v %v", ok, err)
	}
}

// Живой прогон на настоящем S3. Всё пишется под уникальным префиксом и
// убирается после теста.
//
//	ARCHIKON_S3_ENDPOINT=https://… ARCHIKON_S3_BUCKET=… ARCHIKON_S3_KEY=… ARCHIKON_S3_SECRET=…
//	[ARCHIKON_S3_QUOTA=байт] go test ./internal/plugins/s3/ -run Live -v
func TestLiveRoundTrip(t *testing.T) {
	endpoint := os.Getenv("ARCHIKON_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("живой прогон: ARCHIKON_S3_ENDPOINT, _BUCKET, _KEY, _SECRET")
	}
	ctx := context.Background()
	runID := make([]byte, 4)
	_, _ = rand.Read(runID)
	cfg := map[string]any{
		"endpoint":     endpoint,
		"bucket":       os.Getenv("ARCHIKON_S3_BUCKET"),
		"region":       os.Getenv("ARCHIKON_S3_REGION"),
		"prefix":       "archikon-livetest-" + hex.EncodeToString(runID),
		"part_size_mb": 5,
	}
	if q := os.Getenv("ARCHIKON_S3_QUOTA"); q != "" {
		var quota int64
		_ = json.Unmarshal([]byte(q), &quota)
		cfg["quota_bytes"] = quota
	}
	raw, _ := json.Marshal(cfg)
	p, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	creds, _ := json.Marshal(Credentials{AccessKeyID: os.Getenv("ARCHIKON_S3_KEY"), SecretAccessKey: os.Getenv("ARCHIKON_S3_SECRET")})
	t.Cleanup(func() {
		keys, _ := p.List(context.Background(), "", creds)
		for _, k := range keys {
			_ = p.Delete(context.Background(), k, creds)
		}
	})

	free, total, err := p.CheckQuota(ctx, creds)
	if err != nil {
		t.Fatalf("бакет недоступен: %v", err)
	}
	t.Logf("место: свободно %d из %d", free, total)

	// 12 МБ частями по 5 МБ — три части multipart, поток неизвестной длины.
	payload := make([]byte, 12<<20)
	_, _ = rand.Read(payload)
	const key = "sources/src-1/point.bin"
	n, err := p.Put(ctx, key, io.MultiReader(bytes.NewReader(payload)), creds)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("записано %d из %d", n, len(payload))
	}
	if _, err := p.Put(ctx, key, strings.NewReader("другое"), creds); !errors.Is(err, ErrExists) {
		t.Fatalf("существующий ключ перезаписан: %v", err)
	}

	body, err := p.Fetch(ctx, key, creds)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("прочитано не то, что записано: %v", err)
	}

	part, err := p.FetchRange(ctx, key, 7<<20, 100, creds)
	if err != nil {
		t.Fatal(err)
	}
	chunk, _ := io.ReadAll(part)
	_ = part.Close()
	if !bytes.Equal(chunk, payload[7<<20:7<<20+100]) {
		t.Fatal("диапазон прочитан неверно")
	}

	if ok, err := p.CheckIntegrity(ctx, key, int64(len(payload)), creds); err != nil || !ok {
		t.Fatalf("shallow-проверка целого объекта: %v %v", ok, err)
	}
	if ok, _ := p.CheckIntegrity(ctx, key, 1, creds); ok {
		t.Fatal("другой размер не замечен")
	}
	if keys, err := p.List(ctx, "sources/", creds); err != nil || len(keys) != 1 || keys[0] != key {
		t.Fatalf("список: %v %v", keys, err)
	}
	if total > 0 {
		after, _, err := p.CheckQuota(ctx, creds)
		if err != nil || after > free-int64(len(payload))+1<<20 {
			t.Fatalf("занятое не учтено: было свободно %d, стало %d (%v)", free, after, err)
		}
	}

	if err := p.Delete(ctx, key, creds); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, key, creds); err != nil {
		t.Fatalf("повторное удаление — не идемпотентно: %v", err)
	}
	if _, err := p.Fetch(ctx, key, creds); !errors.Is(err, ErrNotFound) {
		t.Fatalf("удалённый ключ читается: %v", err)
	}
	if ok, err := p.CheckIntegrity(ctx, key, int64(len(payload)), creds); err != nil || ok {
		t.Fatalf("удалённый ключ прошёл shallow-проверку: %v %v", ok, err)
	}
}
