// Package throttle — ограничение скорости обмена с назначением.
//
// Основание: design-doc §1.2 (`throttle_bps` — свойство транспорта, не
// политики), §0.1 (v1.6). Ограничение накладывает ядро, обёрткой над любым
// плагином: плагину не нужно уметь его сам, и на S3, папку и будущие
// SFTP/FTP оно действует одинаково (инв. 24 — плагин о нём не знает).
package throttle

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// Limiter — «ведро жетонов» на байты. Один на назначение: задача, проверка и
// самобэкап делят одну полосу, а не получают каждая свою.
//
// Скорость не постоянная: её спрашивают на каждом куске потока (rateAt).
// Поэтому смена окна расписания действует посреди долгой заливки — задача,
// начатая в 19:50 при дневном ограничении, в 20:00 разгоняется сама.
type Limiter struct {
	mu     sync.Mutex
	rateAt func(time.Time) float64 // байт в секунду; 0 — без ограничения
	tokens float64
	last   time.Time

	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

func newLimiter(rateAt func(time.Time) float64) *Limiter {
	return &Limiter{rateAt: rateAt, now: time.Now, sleep: sleepCtx}
}

// New — постоянное ограничение bytesPerSec.
func New(bytesPerSec int64) *Limiter {
	rate := float64(bytesPerSec)
	return newLimiter(func(time.Time) float64 { return rate })
}

// FromBitsPerSecond — постоянное ограничение в битах в секунду, как принято
// для каналов связи (throttle_bps).
func FromBitsPerSecond(bps int64) *Limiter { return New(bps / 8) }

// FromSettings — ограничение по настройкам назначения: обычное плюс
// расписание (v1.7).
func FromSettings(s Settings) *Limiter {
	return newLimiter(func(t time.Time) float64 { return float64(s.BitsAt(t)) / 8 })
}

// burstFor — ведро: десятая доля секунды трафика, не меньше 32 КБ. Поток идёт
// ровно, без рывков «секунду всё, секунду ничего».
func burstFor(rate float64) float64 {
	if b := rate / 10; b > 32<<10 {
		return b
	}
	return 32 << 10
}

// Wait берёт n байт из полосы и, если их не хватает, ждёт. Долг остаётся в
// ведре: следующий читатель подождёт и за него — так суммарная скорость
// держится при любом числе потребителей. Без ограничения долг прощается.
func (l *Limiter) Wait(ctx context.Context, n int) error {
	l.mu.Lock()
	now := l.now()
	rate := l.rateAt(now)
	if rate <= 0 {
		l.tokens, l.last = 0, now
		l.mu.Unlock()
		return ctx.Err()
	}
	burst := burstFor(rate)
	if l.last.IsZero() {
		l.tokens = burst
	} else {
		l.tokens += now.Sub(l.last).Seconds() * rate
		if l.tokens > burst {
			l.tokens = burst
		}
	}
	l.last = now
	l.tokens -= float64(n)
	var wait time.Duration
	if l.tokens < 0 {
		wait = time.Duration(-l.tokens / rate * float64(time.Second))
	}
	l.mu.Unlock()

	if wait > 0 {
		return l.sleep(ctx, wait)
	}
	return ctx.Err()
}

// chunk — сколько читать за раз: ведро при ограничении, крупнее без него.
func (l *Limiter) chunk() int {
	l.mu.Lock()
	rate := l.rateAt(l.now())
	l.mu.Unlock()
	if rate <= 0 {
		return 256 << 10
	}
	return int(burstFor(rate))
}

// Reader — поток, читаемый не быстрее полосы. Крупные чтения режутся до
// размера ведра, чтобы ожидание шло мелкими шагами, вовремя замечало отмену
// и смену окна расписания.
func (l *Limiter) Reader(ctx context.Context, r io.Reader) io.Reader {
	return &reader{ctx: ctx, r: r, l: l}
}

type reader struct {
	ctx context.Context
	r   io.Reader
	l   *Limiter
}

func (r *reader) Read(p []byte) (int, error) {
	if max := r.l.chunk(); len(p) > max {
		p = p[:max]
	}
	n, err := r.r.Read(p)
	if n > 0 {
		if werr := r.l.Wait(r.ctx, n); werr != nil {
			return n, werr
		}
	}
	return n, err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Wrap — назначение с ограничением скорости: заливка (Put) и чтение (Fetch,
// FetchRange) идут через полосу, служебные вызовы — как есть.
func Wrap(plugin sdk.StoragePlugin, l *Limiter) sdk.StoragePlugin {
	return &limited{StoragePlugin: plugin, l: l}
}

type limited struct {
	sdk.StoragePlugin
	l *Limiter
}

func (p *limited) Put(ctx context.Context, key string, r io.Reader, creds []byte) (int64, error) {
	return p.StoragePlugin.Put(ctx, key, p.l.Reader(ctx, r), creds)
}

func (p *limited) Fetch(ctx context.Context, key string, creds []byte) (io.ReadCloser, error) {
	rc, err := p.StoragePlugin.Fetch(ctx, key, creds)
	if err != nil {
		return nil, err
	}
	return readCloser{Reader: p.l.Reader(ctx, rc), Closer: rc}, nil
}

func (p *limited) FetchRange(ctx context.Context, key string, offset, length int64, creds []byte) (io.ReadCloser, error) {
	rc, err := p.StoragePlugin.FetchRange(ctx, key, offset, length, creds)
	if err != nil {
		return nil, err
	}
	return readCloser{Reader: p.l.Reader(ctx, rc), Closer: rc}, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}
