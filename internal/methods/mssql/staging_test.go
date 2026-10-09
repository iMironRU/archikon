package mssql

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// В staging SQL Server убираются только свои брошенные копии: имя от
// stagingFileName и возраст больше суток. Чужие .bak и свежие свои — нет
// (v1.22, инв. 23).
func TestSweepStaleStaging(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := stagingFileName("Бухгалтерия", now.Add(-30*time.Hour))
	fresh := stagingFileName("buh", now.Add(-time.Hour))
	files := map[string]time.Duration{
		old:                       -30 * time.Hour,
		fresh:                     -time.Hour,
		"buh_full.bak":            -72 * time.Hour,
		"archikon_buh_manual.bak": -72 * time.Hour,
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
	if n := sweepStaleStaging(dir, now); n != 1 {
		t.Fatalf("убрано %d, ожидалась 1", n)
	}
	for name := range files {
		_, err := os.Stat(filepath.Join(dir, name))
		if gone := os.IsNotExist(err); gone != (name == old) {
			t.Fatalf("%s: удалён=%v", name, gone)
		}
	}
	if n := sweepStaleStaging(filepath.Join(dir, "нет"), now); n != 0 {
		t.Fatal("нет каталога — а что-то убрано")
	}
}
