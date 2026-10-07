package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/plugins/local"
	"github.com/archikon/archikon/pkg/sdk"
)

// quotaStub — хранилище с заданным ответом о месте.
type quotaStub struct {
	sdk.StoragePlugin
	free, total int64
	err         error
}

func (q quotaStub) CheckQuota(context.Context, []byte) (int64, int64, error) {
	return q.free, q.total, q.err
}

type stubDestinations struct{ storage sdk.StoragePlugin }

func (s stubDestinations) For(context.Context, string) (sdk.StoragePlugin, []byte, error) {
	return s.storage, nil, nil
}

func lowSpaceAlerts(t *testing.T, m *SpaceMonitor) int {
	t.Helper()
	var n int
	if err := m.DB.QueryRow(`SELECT COUNT(*) FROM D_Alerts WHERE alert_type = ?`, AlertLowSpace).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Свободного меньше порога — LOW_SPACE, и не чаще раза в сутки на хранилище
// (мастер §10.6, v1.13). Замер запоминается для списка хранилищ.
func TestSpaceMonitorRaisesLowSpaceOnce(t *testing.T) {
	db := openDB(t)
	plugin, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Время алерта ставит база (текущее), поэтому и часы монитора — от «сейчас».
	now := time.Now().UTC()
	m := &SpaceMonitor{DB: db, Destinations: stubDestinations{quotaStub{StoragePlugin: plugin, free: 5, total: 100}},
		LowPct: 10, Now: func() time.Time { return now }}

	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := lowSpaceAlerts(t, m); n != 1 {
		t.Fatalf("алертов о месте %d, ожидался 1", n)
	}
	var free, total int64
	if err := db.QueryRow(`SELECT free_bytes, total_bytes FROM S_DestinationSpace WHERE destination_ref = 'dst-1'`).
		Scan(&free, &total); err != nil {
		t.Fatal(err)
	}
	if free != 5 || total != 100 {
		t.Fatalf("замер: свободно %d из %d", free, total)
	}

	now = now.Add(time.Hour)
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := lowSpaceAlerts(t, m); n != 1 {
		t.Fatalf("через час алертов %d — напоминание раньше суток", n)
	}
	now = now.Add(24 * time.Hour)
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := lowSpaceAlerts(t, m); n != 2 {
		t.Fatalf("через сутки алертов %d, ожидалось 2", n)
	}
}

// Без квоты места не мерим и не тревожимся; недоступное хранилище — ошибка
// замера, видна в списке, но LOW_SPACE не поднимает.
func TestSpaceMonitorUnlimitedAndErrors(t *testing.T) {
	db := openDB(t)
	plugin, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &SpaceMonitor{DB: db, Destinations: stubDestinations{quotaStub{StoragePlugin: plugin, free: 1 << 62, total: 0}}}
	reps, err := m.Pass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(reps) != 1 || !reps[0].Unlimited || lowSpaceAlerts(t, m) != 0 {
		t.Fatalf("без квоты: %+v", reps)
	}

	m.Destinations = stubDestinations{quotaStub{StoragePlugin: plugin, err: errors.New("нет бакета test")}}
	reps, _ = m.Pass(context.Background())
	var errText string
	if err := db.QueryRow(`SELECT error FROM S_DestinationSpace WHERE destination_ref = 'dst-1'`).Scan(&errText); err != nil {
		t.Fatal(err)
	}
	if reps[0].Err == "" || errText != "нет бакета test" || lowSpaceAlerts(t, m) != 0 {
		t.Fatalf("ошибка замера: %+v, в регистре %q", reps[0], errText)
	}
}
