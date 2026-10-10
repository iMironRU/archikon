package core

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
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
	alert("a-новый", sdk.ClassOperational, AlertBackupFailed, "datetime('now','-3 minutes')")
	alert("a-старый", sdk.ClassOperational, AlertBackupFailed, "datetime('now','-2 hours')")
	alert("a-gov", sdk.ClassGovernance, "COPY_DETECTED", "datetime('now','-3 minutes')")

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
	alert("a-второй", sdk.ClassOperational, AlertLowSpace, "datetime('now','-3 minutes')")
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
	alert("a-третий", sdk.ClassOperational, AlertSelfBackupNotConfigured, "datetime('now','-3 minutes')")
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

// Склейка (v1.27): однотипные алерты — одно сообщение со списком баз;
// свежая группа ждёт тишины; governance — всегда по одному.
func TestDispatchGroupsAlerts(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	mustExec(t, db, `INSERT INTO R_NotificationChannels
		(id, name, plugin_type, subscribed_classes, enabled, subscribed_since)
		VALUES ('ch', 'Дежурный', 'fake', '["OPERATIONAL","GOVERNANCE"]', 1, datetime('now','-1 hour'))`)
	for i := 2; i <= 12; i++ {
		mustExec(t, db, `INSERT INTO R_Sources (native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status)
			VALUES (?, ?, 'CLIENT_SERVER', 'MSSQL', ?, 'SQL', 'OK')`,
			"src-"+itoa(i), "База "+itoa(i), "sql01:1433/b"+itoa(i))
	}
	n := 0
	alert := func(class, typ, src, created string) {
		n++
		mustExec(t, db, `INSERT INTO D_Alerts (id, alert_class, alert_type, severity, source_ref, payload_json, created_at)
			VALUES (?, ?, ?, 'HIGH', NULLIF(?, ''), '{"reason":"sql01 недоступен"}', `+created+`)`, "a"+itoa(n), class, typ, src)
	}
	for i := 2; i <= 12; i++ {
		alert(sdk.ClassOperational, AlertBackupFailed, "src-"+itoa(i), "datetime('now','-3 minutes')")
	}
	alert(sdk.ClassGovernance, "COPY_DETECTED", "src-2", "datetime('now','-3 minutes')")
	alert(sdk.ClassGovernance, "COPY_DETECTED", "src-3", "datetime('now','-3 minutes')")
	alert(sdk.ClassOperational, AlertLowSpace, "", "CURRENT_TIMESTAMP") // свежий — ждёт тишины

	f := &fakeNotifier{}
	rep, err := DispatchNotifications(ctx, db, fakeNotifiers{"ch": f}, "srv")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.sent) != 3 || rep.Sent != 13 {
		t.Fatalf("сообщений %d (ожидалось 3: группа и два governance), доставок %d: %+v", len(f.sent), rep.Sent, rep)
	}
	g := f.sent[0]
	if g.Subject != "Задача бэкапа упала — 11 баз" || !strings.Contains(g.BodyPlain, "У всех: Копия не снялась: sql01 недоступен") ||
		!strings.Contains(g.BodyPlain, "…и ещё 1") || strings.Count(g.BodyPlain, "• ") != 10 {
		t.Fatalf("склеенное сообщение:\n%s\n%s", g.Subject, g.BodyPlain)
	}
	for _, m := range f.sent[1:] {
		if m.Class != sdk.ClassGovernance || !strings.HasPrefix(m.Subject, "Найдена копия защищаемых данных — База ") {
			t.Fatalf("governance склеен или не тот: %q", m.Subject)
		}
	}
	if countDeliveries(t, db, "ch") != 14 {
		t.Fatal("свежий алерт не в очереди")
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM S_AlertDeliveries WHERE alert_ref = 'a14'`).Scan(&status); err != nil || status != "PENDING" {
		t.Fatalf("свежий алерт ушёл раньше тишины: %s %v", status, err)
	}
}

func itoa(i int) string { return strconv.Itoa(i) }
