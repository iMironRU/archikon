package throttle

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// fakeClock — время, которое идёт только от сна: тест считает, сколько
// ограничитель заставил ждать, и не ждёт сам.
type fakeClock struct {
	now   time.Time
	slept time.Duration
}

func (c *fakeClock) attach(l *Limiter) *Limiter {
	c.now = time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return c.now }
	l.sleep = func(_ context.Context, d time.Duration) error {
		c.slept += d
		c.now = c.now.Add(d)
		return nil
	}
	return l
}

// 10 МБ при 1 МБ/с — около 10 секунд, сколько бы кусками их ни читали.
func TestReaderHoldsRate(t *testing.T) {
	clock := &fakeClock{}
	l := clock.attach(New(1 << 20))

	n, err := io.Copy(io.Discard, l.Reader(context.Background(), bytes.NewReader(make([]byte, 10<<20))))
	if err != nil || n != 10<<20 {
		t.Fatalf("прочитано %d (%v)", n, err)
	}
	// Первое ведро (0,1 с) — без ожидания.
	if clock.slept < 9800*time.Millisecond || clock.slept > 10*time.Second {
		t.Fatalf("10 МБ при 1 МБ/с прошли за %s", clock.slept)
	}
}

// Полоса одна на назначение: двое потребителей вместе не быстрее неё.
func TestLimiterIsSharedBudget(t *testing.T) {
	clock := &fakeClock{}
	l := clock.attach(New(1 << 20))
	for i := 0; i < 2; i++ {
		if _, err := io.Copy(io.Discard, l.Reader(context.Background(), bytes.NewReader(make([]byte, 5<<20)))); err != nil {
			t.Fatal(err)
		}
	}
	if clock.slept < 9800*time.Millisecond {
		t.Fatalf("два потока по 5 МБ на общей полосе 1 МБ/с прошли за %s", clock.slept)
	}
}

func TestBitsPerSecond(t *testing.T) {
	// 80 Мбит/с — это 10 МБ/с (десятичные мегабиты, как у провайдеров).
	if got := FromBitsPerSecond(80_000_000).rateAt(time.Now()); got != 10_000_000 {
		t.Fatalf("80 Мбит/с → %v байт/с", got)
	}
}

func TestCancelStopsWaiting(t *testing.T) {
	l := New(1024) // очень медленно: ожидание реальное, его прервёт отмена
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := io.Copy(io.Discard, l.Reader(ctx, bytes.NewReader(make([]byte, 1<<20))))
	if err == nil {
		t.Fatal("отмена задачи не остановила медленную заливку")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("отмена заметна только через %s", time.Since(start))
	}
}

// stubStorage — назначение, которое просто вычитывает поток.
type stubStorage struct {
	sdk.StoragePlugin
	got []byte
}

func (s *stubStorage) Manifest() sdk.StorageManifest {
	return sdk.StorageManifest{PluginType: "s3", SupportsStreaming: true}
}

func (s *stubStorage) Put(_ context.Context, _ string, r io.Reader, _ []byte) (int64, error) {
	b, err := io.ReadAll(r)
	s.got = b
	return int64(len(b)), err
}

func (s *stubStorage) Fetch(context.Context, string, []byte) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(strings.Repeat("x", 3<<20))), nil
}

// Обёртка не меняет ни данных, ни манифеста — только темп.
func TestWrapLimitsPutAndFetch(t *testing.T) {
	clock := &fakeClock{}
	l := clock.attach(New(1 << 20))
	inner := &stubStorage{}
	p := Wrap(inner, l)

	if p.Manifest() != inner.Manifest() {
		t.Fatal("обёртка изменила манифест назначения")
	}
	payload := bytes.Repeat([]byte("a"), 2<<20)
	if n, err := p.Put(context.Background(), "k", bytes.NewReader(payload), nil); err != nil || n != int64(len(payload)) {
		t.Fatalf("Put: %d %v", n, err)
	}
	if !bytes.Equal(inner.got, payload) {
		t.Fatal("обёртка исказила данные")
	}
	afterPut := clock.slept

	rc, err := p.Fetch(context.Background(), "k", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, rc); err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if afterPut < 1800*time.Millisecond || clock.slept-afterPut < 2800*time.Millisecond {
		t.Fatalf("ограничение не сработало: Put ждал %s, Fetch %s", afterPut, clock.slept-afterPut)
	}
}
