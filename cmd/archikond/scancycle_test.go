package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/archikon/archikon/internal/store"
)

// Экран настроек видит, что сканер ищет и чем кончился проход (v1.13).
func TestScanRunnerStatus(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dir := t.TempDir()
	t.Setenv("ARCHIKON_SCAN_DIRS", dir)
	t.Setenv("ARCHIKON_SCAN_SRVINFO", "1")
	t.Setenv("ARCHIKON_SCAN_EVERY", "10m")

	r := newScanRunner(db)
	st := r.Status()
	if !st.Enabled || st.Every != "10m" || st.Source != "env" || len(st.Providers) != 2 {
		t.Fatalf("настройка: %+v", st)
	}
	if st.Providers[0].Kind != "dirs" || st.Providers[0].Paths[0] != dir || !st.Providers[1].Default {
		t.Fatalf("поставщики: %+v", st.Providers)
	}
	if st.LastRunAt != nil {
		t.Fatal("проход ещё не запускался")
	}

	// Проход — на пустых каталогах: стандартные пути srvinfo на машине
	// разработчика ведут к настоящему кластеру.
	t.Setenv("ARCHIKON_SCAN_SRVINFO", t.TempDir())
	r = newScanRunner(db)
	r.maybeRun(context.Background())
	st = r.Status()
	if st.LastRunAt == nil || st.LastFound == nil || st.LastFound.Seen != 0 {
		t.Fatalf("после прохода: %+v", st)
	}
}
