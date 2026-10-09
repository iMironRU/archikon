package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// На старте staging ядра пуст: всё в нём — от задач, оборванных падением
// демона, включая снимок состояния открытым текстом (v1.22).
func TestSweepStagingDir(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"pt-1.staging", "archikon_pt-2.verify", "selfbackup-20261009T000000Z.db"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "вложенный", "ещё"), 0o750); err != nil {
		t.Fatal(err)
	}
	removed, err := SweepStagingDir(dir)
	if err != nil || len(removed) != 4 {
		t.Fatalf("убрано %v, ошибка %v", removed, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("в staging осталось %d", len(entries))
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("сам каталог staging удалён")
	}
	if removed, err := SweepStagingDir(filepath.Join(dir, "нет")); err != nil || removed != nil {
		t.Fatalf("нет каталога: %v %v", removed, err)
	}
}

// В чужом staging (SQL Server) убираются только свои брошенные копии для
// проверки: старше суток и по своему имени (v1.22).
func TestSweepStaleVerifyCopies(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	files := map[string]time.Duration{
		"archikon_старая.verify": -25 * time.Hour,
		"archikon_свежая.verify": -time.Hour,
		"чужой_бэкап.bak":        -48 * time.Hour,
		"archikon_db_x.bak":      -48 * time.Hour, // это мусор метода, не ядра
	}
	for name, age := range files {
		full := filepath.Join(dir, name)
		if err := os.WriteFile(full, []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(full, now.Add(age), now.Add(age)); err != nil {
			t.Fatal(err)
		}
	}
	if n := sweepStaleVerifyCopies(dir, now); n != 1 {
		t.Fatalf("убрано %d, ожидалась 1", n)
	}
	for name := range files {
		_, err := os.Stat(filepath.Join(dir, name))
		if gone := os.IsNotExist(err); gone != (name == "archikon_старая.verify") {
			t.Fatalf("%s: удалён=%v", name, gone)
		}
	}
}

type sweepingStorage struct {
	sdk.StoragePlugin
	immutable bool
	prefixes  []string
}

func (s *sweepingStorage) Manifest() sdk.StorageManifest {
	return sdk.StorageManifest{IsImmutable: s.immutable}
}

func (s *sweepingStorage) SweepPartials(_ context.Context, prefix string, _ []byte) (int, error) {
	s.prefixes = append(s.prefixes, prefix)
	return 1, nil
}

// Ядро просит убрать недописанное в каталоге базы; на immutable — не просит:
// там ничего не удаляют (v1.22).
func TestSweepPartialsRespectsImmutable(t *testing.T) {
	st := &sweepingStorage{}
	if n := sweepPartials(context.Background(), st, "sources/src-1/", nil); n != 1 || len(st.prefixes) != 1 || st.prefixes[0] != "sources/src-1/" {
		t.Fatalf("уборка не позвана как надо: %d %v", n, st.prefixes)
	}
	worm := &sweepingStorage{immutable: true}
	if n := sweepPartials(context.Background(), worm, "sources/src-1/", nil); n != 0 || len(worm.prefixes) != 0 {
		t.Fatal("на immutable позвана уборка")
	}
}
