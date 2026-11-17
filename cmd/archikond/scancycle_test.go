package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/api"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/store"
)

func scanDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func saveScanSetting(t *testing.T, db *sql.DB, s intent.ScanSetting) {
	t.Helper()
	raw, _ := json.Marshal(s)
	if _, err := db.Exec(`INSERT INTO R_InstanceSettings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, intent.SettingScan, string(raw)); err != nil {
		t.Fatal(err)
	}
}

// Экран настроек видит, что сканер ищет и чем кончился проход (v1.13).
func TestScanRunnerStatus(t *testing.T) {
	db := scanDB(t)
	ctx := context.Background()
	dir := t.TempDir()
	t.Setenv("ARCHIKON_SCAN_DIRS", dir)
	t.Setenv("ARCHIKON_SCAN_SRVINFO", "1")
	t.Setenv("ARCHIKON_SCAN_EVERY", "10m")

	r := newScanRunner(db, nil)
	st := r.Status(ctx)
	if !st.Enabled || st.Every != "10m" || st.Source != "env" || len(st.Providers) != 2 {
		t.Fatalf("настройка: %+v", st)
	}
	if st.Providers[0].Kind != "dirs" || st.Providers[0].Paths[0] != dir || !st.Providers[1].Default {
		t.Fatalf("поставщики: %+v", st.Providers)
	}
	if !st.Config.SrvInfo || len(st.Config.Dirs) != 1 || len(st.SrvInfoDefaults) == 0 {
		t.Fatalf("настройка в виде формы: %+v", st)
	}
	if st.LastRunAt != nil {
		t.Fatal("проход ещё не запускался")
	}

	// Проход — на пустых каталогах: стандартные пути srvinfo на машине
	// разработчика ведут к настоящему кластеру.
	t.Setenv("ARCHIKON_SCAN_SRVINFO", t.TempDir())
	r = newScanRunner(db, nil)
	r.maybeRun(ctx)
	st = r.Status(ctx)
	if st.LastRunAt == nil || st.LastFound == nil || st.LastFound.Seen != 0 {
		t.Fatalf("после прохода: %+v", st)
	}
}

// Сохранённая настройка главнее окружения и применяется без перезапуска
// (v1.24); «0» выключает сканер, «искать сейчас» тогда отказывает.
func TestScanSettingOverridesEnv(t *testing.T) {
	db := scanDB(t)
	ctx := context.Background()
	t.Setenv("ARCHIKON_SCAN_DIRS", t.TempDir())
	t.Setenv("ARCHIKON_SCAN_EVERY", "10m")
	r := newScanRunner(db, nil)

	other := t.TempDir()
	saveScanSetting(t, db, intent.ScanSetting{Every: "30m", Dirs: []string{other}, V8i: true})
	st := r.Status(ctx)
	if st.Source != "setting" || st.Every != "30m" || len(st.Providers) != 2 || st.Providers[0].Paths[0] != other {
		t.Fatalf("настройка не главнее окружения: %+v", st)
	}

	saveScanSetting(t, db, intent.ScanSetting{Every: "0", Dirs: []string{other}})
	if st := r.Status(ctx); st.Enabled {
		t.Fatalf("«0» не выключил сканер: %+v", st)
	}
	if err := r.RunNow(ctx); err != api.ErrScanOff {
		t.Fatalf("искать сейчас при выключенном: %v", err)
	}
}

// «Искать сейчас» (v1.24): проход вне периода — сразу, без ожидания.
func TestScanRunNow(t *testing.T) {
	db := scanDB(t)
	ctx := context.Background()
	saveScanSetting(t, db, intent.ScanSetting{Every: "1h", Dirs: []string{t.TempDir()}})
	r := newScanRunner(db, nil)
	r.maybeRun(ctx)
	first := *r.Status(ctx).LastRunAt

	r.maybeRun(ctx) // период не вышел — прохода нет
	if got := *r.Status(ctx).LastRunAt; !got.Equal(first) {
		t.Fatal("проход раньше периода")
	}
	if err := r.RunNow(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.wake:
	default:
		t.Fatal("цикл демона не разбужен")
	}
	if !r.Status(ctx).Running {
		t.Fatal("запрошенный проход не виден на экране")
	}
	r.now = func() time.Time { return first.Add(time.Second) }
	r.maybeRun(ctx)
	if got := *r.Status(ctx).LastRunAt; !got.After(first) {
		t.Fatal("«искать сейчас» не прошёл вне периода")
	}
}
