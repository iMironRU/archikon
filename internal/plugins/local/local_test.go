package local

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/archikon/archikon/internal/naming"
)

func newTestPlugin(t *testing.T) *Plugin {
	t.Helper()
	p, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func put(t *testing.T, p *Plugin, key, body string) int64 {
	t.Helper()
	n, err := p.Put(context.Background(), key, strings.NewReader(body), nil)
	if err != nil {
		t.Fatalf("Put(%s): %v", key, err)
	}
	return n
}

func TestPutFetchRoundTrip(t *testing.T) {
	p := newTestPlugin(t)
	const key = "sources/src-1/Бухгалтерия_20260714_0300_a1b2.bin"
	const body = "содержимое копии"

	if n := put(t, p, key, body); n != int64(len(body)) {
		t.Fatalf("записано %d байт, ожидалось %d", n, len(body))
	}

	r, err := p.Fetch(context.Background(), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Fatalf("прочитано %q, ожидалось %q", got, body)
	}
}

// Перезапись запрещена (naming §4): под существующим ключом может лежать
// чужая живая точка.
func TestPutRefusesOverwrite(t *testing.T) {
	p := newTestPlugin(t)
	const key = "sources/src-1/a.bin"
	put(t, p, key, "первая")

	_, err := p.Put(context.Background(), key, strings.NewReader("вторая"), nil)
	if !errors.Is(err, ErrExists) {
		t.Fatalf("ожидался ErrExists, получено %v", err)
	}

	r, err := p.Fetch(context.Background(), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, _ := io.ReadAll(r)
	if string(got) != "первая" {
		t.Fatalf("артефакт затёрт: %q", got)
	}
}

// Оборванная заливка не должна оставить обрубок под настоящим ключом:
// иначе он выглядит как готовый артефакт.
func TestPutLeavesNoArtifactOnFailure(t *testing.T) {
	p := newTestPlugin(t)
	const key = "sources/src-1/broken.bin"

	_, err := p.Put(context.Background(), key, &failingReader{after: 4}, nil)
	if err == nil {
		t.Fatal("Put с обрывом завершился успешно")
	}

	if _, err := p.Fetch(context.Background(), key, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("под ключом оказался обрубок: %v", err)
	}
	keys, err := p.List(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("после обрыва видны ключи %v", keys)
	}
}

func TestPutHonoursContextCancel(t *testing.T) {
	p := newTestPlugin(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := p.Put(ctx, "sources/src-1/a.bin", strings.NewReader("данные"), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ожидалась отмена контекста, получено %v", err)
	}
}

func TestFetchRange(t *testing.T) {
	p := newTestPlugin(t)
	const key = "sources/src-1/a.bin"
	put(t, p, key, "0123456789")

	r, err := p.FetchRange(context.Background(), key, 3, 4, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "3456" {
		t.Fatalf("кусок = %q, ожидался 3456", got)
	}
}

func TestListByPrefix(t *testing.T) {
	p := newTestPlugin(t)
	put(t, p, "sources/src-1/a.bin", "a")
	put(t, p, "sources/src-1/a.meta.yml", "meta")
	put(t, p, "sources/src-2/b.bin", "b")
	put(t, p, naming.SelfPrefix+"20260714T030012Z.selfbackup", "self")

	// DR идёт по префиксу: это и есть смысл машинной части ключа.
	got, err := p.List(context.Background(), "sources/src-1/", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"sources/src-1/a.bin", "sources/src-1/a.meta.yml"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("list = %v, ожидалось %v", got, want)
	}

	selfBackups, err := p.List(context.Background(), naming.SelfPrefix, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(selfBackups) != 1 {
		t.Fatalf("самобэкапов %d, ожидался 1: %v", len(selfBackups), selfBackups)
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	p := newTestPlugin(t)
	const key = "sources/src-1/a.bin"
	put(t, p, key, "данные")

	for range 2 {
		if err := p.Delete(context.Background(), key, nil); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if _, err := p.Fetch(context.Background(), key, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("артефакт пережил удаление: %v", err)
	}
}

func TestCheckIntegrityIsShallow(t *testing.T) {
	p := newTestPlugin(t)
	const key = "sources/src-1/a.bin"
	const body = "данные"
	put(t, p, key, body)
	ctx := context.Background()

	ok, err := p.CheckIntegrity(ctx, key, int64(len(body)), nil)
	if err != nil || !ok {
		t.Fatalf("целостность = %v (%v), ожидалось true", ok, err)
	}

	ok, err = p.CheckIntegrity(ctx, key, int64(len(body))+1, nil)
	if err != nil || ok {
		t.Fatalf("размер разошёлся, но проверка = %v (%v)", ok, err)
	}

	// Пропавший артефакт — не ошибка вызова, а честное «нет».
	ok, err = p.CheckIntegrity(ctx, "sources/src-1/нет.bin", 1, nil)
	if err != nil || ok {
		t.Fatalf("для отсутствующего ключа получено %v (%v)", ok, err)
	}
}

func TestCheckQuotaReportsSpace(t *testing.T) {
	p := newTestPlugin(t)
	free, total, err := p.CheckQuota(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if total <= 0 || free < 0 || free > total {
		t.Fatalf("место: свободно %d из %d — бессмысленные значения", free, total)
	}
}

// Ключ строит ядро, но плагин не обязан ему верить: выход за пределы
// назначения означал бы запись мимо тома, на который считался pre-flight.
func TestResolveRefusesEscape(t *testing.T) {
	p := newTestPlugin(t)
	ctx := context.Background()

	for _, key := range []string{
		"../снаружи.bin",
		"sources/../../снаружи.bin",
		`..\снаружи.bin`,
		"",
	} {
		if _, err := p.Put(ctx, key, strings.NewReader("x"), nil); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("ключ %q не отвергнут: %v", key, err)
		}
	}

	entries, err := os.ReadDir(filepath.Dir(p.BaseDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), "снаружи") {
			t.Fatalf("запись ушла за пределы назначения: %s", e.Name())
		}
	}
}

func TestManifestDoesNotClaimImmutability(t *testing.T) {
	p := newTestPlugin(t)
	m := p.Manifest()
	if m.IsImmutable {
		t.Fatal("папка объявлена immutable: ядро перестанет звать Delete и понадеется на WORM")
	}
	if !m.SupportsStreaming {
		t.Fatal("папка обязана поддерживать потоковую запись — иначе ядро всегда стейджит")
	}
}

type failingReader struct{ after int }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.after <= 0 {
		return 0, errors.New("обрыв источника")
	}
	n := min(len(p), f.after)
	for i := range n {
		p[i] = 'x'
	}
	f.after -= n
	return n, nil
}

// Недописанное упавшим процессом убирается под префиксом; готовые ключи и
// чужие каталоги не трогаются (v1.22).
func TestSweepPartials(t *testing.T) {
	p := newTestPlugin(t)
	put(t, p, "sources/src-1/a.bin", "готово")
	for _, key := range []string{"sources/src-1/a.bin.part-0123456789abcdef", "sources/src-2/b.bin.part-0123456789abcdef"} {
		full := filepath.Join(p.BaseDir, filepath.FromSlash(key))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("обрубок"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	n, err := p.SweepPartials(context.Background(), "sources/src-1/", nil)
	if err != nil || n != 1 {
		t.Fatalf("убрано %d, ошибка %v; ожидался 1", n, err)
	}
	if _, err := os.Stat(filepath.Join(p.BaseDir, "sources", "src-1", "a.bin.part-0123456789abcdef")); !os.IsNotExist(err) {
		t.Fatal("недописанный под префиксом остался")
	}
	if _, err := os.Stat(filepath.Join(p.BaseDir, "sources", "src-2", "b.bin.part-0123456789abcdef")); err != nil {
		t.Fatal("тронут недописанный другой базы")
	}
	if _, err := os.Stat(filepath.Join(p.BaseDir, "sources", "src-1", "a.bin")); err != nil {
		t.Fatal("тронут готовый артефакт")
	}
	if n, err := p.SweepPartials(context.Background(), "sources/нет/", nil); err != nil || n != 0 {
		t.Fatalf("пустой каталог: %d %v", n, err)
	}
}
