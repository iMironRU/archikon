package core

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/archikon/archikon/pkg/sdk"
)

type fakeNotifier struct {
	sent []sdk.Message
	fail error
}

func (f *fakeNotifier) Manifest() sdk.NotifierManifest {
	return sdk.NotifierManifest{PluginType: "fake"}
}
func (f *fakeNotifier) Send(_ context.Context, m sdk.Message, _ []byte) error {
	if f.fail != nil {
		return f.fail
	}
	f.sent = append(f.sent, m)
	return nil
}

type fakeNotifiers map[string]*fakeNotifier

func (f fakeNotifiers) Notifier(_ context.Context, id string) (sdk.NotifierPlugin, []byte, error) {
	n, ok := f[id]
	if !ok {
		return nil, nil, errors.New("нет канала")
	}
	return n, nil, nil
}

// Доставка по классу подписки, без архива старого, с повтором и отказом
// через сутки (мастер §11, design-doc v1.26).
func TestDispatchNotifications(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	mustExec(t, db, `INSERT INTO R_NotificationChannels
		(id, name, plugin_type, subscribed_classes, enabled, subscribed_since)
		VALUES ('ch-on', 'Дежурный', 'fake', '["OPERATIONAL"]', 1, datetime('now','-1 hour')),
		       ('ch-off', 'Выключен', 'fake', '["OPERATIONAL"]', 0, datetime('now','-1 hour'))`)
	alert := func(id, class, typ, created string) {
		mustExec(t, db, `INSERT INTO D_Alerts (id, alert_class, alert_type, severity, source_ref, payload_json, created_at)
			VALUES (?, ?, ?, 'HIGH', 'src-1', '{"reason":"нет учётки"}', `+created+`)`, id, class, typ)
	}
	alert("a-новый", sdk.ClassOperational, AlertBackupFailed, "CURRENT_TIMESTAMP")
	alert("a-старый", sdk.ClassOperational, AlertBackupFailed, "datetime('now','-2 hours')")
	alert("a-gov", sdk.ClassGovernance, "COPY_DETECTED", "CURRENT_TIMESTAMP")

	on := &fakeNotifier{}
	n := fakeNotifiers{"ch-on": on, "ch-off": &fakeNotifier{}}
	rep, err := DispatchNotifications(ctx, db, n, "srv-1c")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Enqueued != 1 || rep.Sent != 1 || len(on.sent) != 1 {
		t.Fatalf("проход: %+v, отправлено %d", rep, len(on.sent))
	}
	m := on.sent[0]
	if m.Subject != "Задача бэкапа упала — Бухгалтерия" || m.BodyPlain != "Копия не снялась: нет учётки" || m.Payload[sdk.PayloadSource] != "Бухгалтерия" ||
		m.Payload[sdk.PayloadSeverity] != "важно" || m.Payload[sdk.PayloadInstance] != "srv-1c" {
		t.Fatalf("сообщение: %+v", m)
	}
	if n := countDeliveries(t, db, "ch-off"); n != 0 {
		t.Fatalf("выключенный канал копит: %d", n)
	}

	// Второй проход — ничего нового: доставленное не повторяется.
	if rep, _ := DispatchNotifications(ctx, db, n, "srv-1c"); rep.Sent != 0 || rep.Enqueued != 0 {
		t.Fatalf("повторная доставка: %+v", rep)
	}

	// Канал сломался: повтор позже, сразу — не трогаем.
	alert("a-второй", sdk.ClassOperational, AlertLowSpace, "CURRENT_TIMESTAMP")
	on.fail = errors.New("сервер недоступен")
	rep, _ = DispatchNotifications(ctx, db, n, "srv-1c")
	if rep.Retried != 1 || rep.Failed != 0 {
		t.Fatalf("сбой канала: %+v", rep)
	}
	if rep, _ := DispatchNotifications(ctx, db, n, "srv-1c"); rep.Retried != 0 {
		t.Fatalf("повтор раньше паузы: %+v", rep)
	}
	var lastErr string
	if err := db.QueryRow(`SELECT last_error FROM S_AlertDeliveries WHERE alert_ref = 'a-второй'`).Scan(&lastErr); err != nil || lastErr != "сервер недоступен" {
		t.Fatalf("последняя ошибка: %q %v", lastErr, err)
	}

	// Сутки без успеха — сдаёмся.
	mustExec(t, db, `UPDATE S_AlertDeliveries SET first_attempt_at = datetime('now','-2 days'), next_attempt_at = datetime('now','-1 minute')
		WHERE alert_ref = 'a-второй'`)
	rep, _ = DispatchNotifications(ctx, db, n, "srv-1c")
	if rep.Failed != 1 {
		t.Fatalf("сутки без успеха: %+v", rep)
	}

	// Канал починили — следующий алерт уходит.
	on.fail = nil
	alert("a-третий", sdk.ClassOperational, AlertSelfBackupNotConfigured, "CURRENT_TIMESTAMP")
	if rep, _ := DispatchNotifications(ctx, db, n, "srv-1c"); rep.Sent != 1 {
		t.Fatalf("после починки: %+v", rep)
	}
}

func countDeliveries(t *testing.T, db *sql.DB, channel string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM S_AlertDeliveries WHERE channel_ref = ?`, channel).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Тексты алертов — как на экране «Алерты».
func TestAlertBody(t *testing.T) {
	for _, c := range []struct {
		typ     string
		payload map[string]any
		want    string
	}{
		{AlertLowSpace, map[string]any{"свободно": float64(5 << 30), "всего": float64(100 << 30), "порог_процент": float64(10)}, "Свободно 5 ГБ из 100 ГБ — меньше 10 %."},
		{AlertSourceNotReady, map[string]any{"reasons": []any{"нет учётки", "нет прав"}}, "нет учётки; нет прав. Ночная копия упадёт, если не починить."},
		{AlertNoBackupForDays, map[string]any{"была_ли_копия": false}, "Копий этой базы ещё не было, хотя она под защитой."},
		{AlertStorageUnreachable, map[string]any{"хранилище": "SFTP", "reason": "отказ входа"}, "SFTP: отказ входа. Копиям некуда ложиться."},
	} {
		if got := AlertBody(c.typ, c.payload); got != c.want {
			t.Fatalf("%s: %q, ожидалось %q", c.typ, got, c.want)
		}
	}
}
