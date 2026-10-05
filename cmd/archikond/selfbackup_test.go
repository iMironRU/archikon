package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/api"
	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/plugins/local"
	"github.com/archikon/archikon/internal/selfbackup"
	"github.com/archikon/archikon/internal/store"
	"github.com/archikon/archikon/pkg/sdk"
)

// folderRegistry — назначение-папка или отказ, как у недоступного бакета.
type folderRegistry struct {
	plugin *local.Plugin
	err    error
}

func (f *folderRegistry) For(context.Context, string) (sdk.StoragePlugin, []byte, error) {
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.plugin, nil, nil
}

func newRunner(t *testing.T) (*selfBackupRunner, *folderRegistry) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	keyring, err := crypto.Initialize(context.Background(), db, "секретная фраза", crypto.KDFParams{N: 1 << 10, R: 8, P: 1})
	if err != nil {
		t.Fatal(err)
	}
	plugin, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := &folderRegistry{plugin: plugin}
	r := newSelfBackup(db, keyring, reg, t.TempDir())
	r.envDest, r.envEvery = "", defaultSelfBackupEvery
	return r, reg
}

func setSelfBackup(t *testing.T, r *selfBackupRunner, dest, every string) {
	t.Helper()
	payload, _ := json.Marshal(intent.SelfBackupSetting{DestinationID: dest, Every: every})
	if _, err := intent.New(r.db).Record(context.Background(), intent.Event{
		EntityType: intent.EntityInstanceSetting, EntityID: intent.SettingSelfBackup,
		Action: intent.ActionUpdate, Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}
}

func stored(t *testing.T, reg *folderRegistry) int {
	t.Helper()
	list, err := selfbackup.List(context.Background(), reg.plugin, nil)
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

// Настройка из журнала главнее окружения; пустое назначение в ней — оператор
// выключил самобэкап, и окружение его не включает (v1.11).
func TestSelfBackupConfigSources(t *testing.T) {
	r, _ := newRunner(t)
	ctx := context.Background()

	if cfg, _ := r.config(ctx); cfg.source != "none" || cfg.dest != "" {
		t.Fatalf("без настройки и окружения: %+v", cfg)
	}
	r.envDest, r.envEvery = "dst-env", 12*time.Hour
	if cfg, _ := r.config(ctx); cfg.source != "env" || cfg.dest != "dst-env" || cfg.every != 12*time.Hour {
		t.Fatalf("из окружения: %+v", cfg)
	}
	setSelfBackup(t, r, "dst-1", "6h")
	if cfg, _ := r.config(ctx); cfg.source != "setting" || cfg.dest != "dst-1" || cfg.every != 6*time.Hour {
		t.Fatalf("из настройки: %+v", cfg)
	}
	setSelfBackup(t, r, "", "")
	if cfg, _ := r.config(ctx); cfg.source != "setting" || cfg.dest != "" {
		t.Fatalf("выключен в настройке: %+v", cfg)
	}
	if err := r.RunNow(); !errors.Is(err, api.ErrSelfBackupOff) {
		t.Fatalf("«сделать сейчас» у выключенного: %v", err)
	}
}

// Перезапуск демона не снимает лишний самобэкап: последний ищется в самом
// назначении. «Сделать сейчас» снимает и без оглядки на период.
func TestSelfBackupHonoursStoredAndRunNow(t *testing.T) {
	r, reg := newRunner(t)
	ctx := context.Background()
	setSelfBackup(t, r, "dst-1", "24h")

	r.maybeRun(ctx)
	if n := stored(t, reg); n != 1 {
		t.Fatalf("первый проход: самобэкапов %d", n)
	}

	// «Перезапуск»: новый раннер того же инстанса.
	fresh := newSelfBackup(r.db, r.keyring, reg, r.stagingDir)
	fresh.envDest = ""
	fresh.now = func() time.Time { return time.Now().Add(time.Second) }
	fresh.maybeRun(ctx)
	if n := stored(t, reg); n != 1 {
		t.Fatalf("после перезапуска снят лишний: самобэкапов %d", n)
	}

	if err := fresh.RunNow(); err != nil {
		t.Fatal(err)
	}
	fresh.maybeRun(ctx)
	if n := stored(t, reg); n != 2 {
		t.Fatalf("«сделать сейчас»: самобэкапов %d", n)
	}

	st, err := fresh.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != "setting" || st.Every != "24h" || len(st.Stored) != 2 || st.LastAt == nil || st.NextAt == nil {
		t.Fatalf("статус: %+v", st)
	}
}

// Провал — операционный алерт (мастер §11.1) и пауза перед повтором, а не
// попытка каждую минуту.
func TestSelfBackupFailureAlertsAndBacksOff(t *testing.T) {
	r, reg := newRunner(t)
	ctx := context.Background()
	setSelfBackup(t, r, "dst-1", "24h")
	reg.err = errors.New("бакет недоступен")

	r.maybeRun(ctx)
	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.LastError == "" || st.LastErrorAt == nil {
		t.Fatalf("ошибка не видна в статусе: %+v", st)
	}
	var alerts int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM D_Alerts WHERE alert_type = ?`, core.AlertSelfBackupFailed).Scan(&alerts); err != nil {
		t.Fatal(err)
	}
	if alerts != 1 {
		t.Fatalf("алертов о самобэкапе %d", alerts)
	}

	// Назначение ожило, но пауза ещё идёт — без просьбы оператора не снимаем.
	reg.err = nil
	r.maybeRun(ctx)
	if n := stored(t, reg); n != 0 {
		t.Fatalf("повтор без паузы: самобэкапов %d", n)
	}
	r.now = func() time.Time { return time.Now().Add(selfBackupRetry + time.Minute) }
	r.maybeRun(ctx)
	if n := stored(t, reg); n != 1 {
		t.Fatalf("после паузы: самобэкапов %d", n)
	}
	if st, _ := r.Status(ctx); st.LastError != "" {
		t.Fatalf("удачный самобэкап не снял ошибку: %+v", st)
	}
}
