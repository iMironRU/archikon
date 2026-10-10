package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/store"
	"github.com/archikon/archikon/pkg/sdk"
)

type fakeDestinations struct{ byID map[string]*fakeStorage }

func (f fakeDestinations) For(_ context.Context, id string) (sdk.StoragePlugin, []byte, error) {
	s, ok := f.byID[id]
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s", ErrDestinationUnknown, id)
	}
	return s, nil, nil
}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	mustExec(t, db, `INSERT INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status)
		VALUES ('src-1','Бухгалтерия','CLIENT_SERVER','MSSQL','srv:1433/buh','SQL','OK')`)
	mustExec(t, db, `INSERT INTO R_Destinations
		(id, name, plugin_type, connection_endpoint, capabilities_json)
		VALUES ('dst-1','Папка','local','{}','{}')`)
	mustExec(t, db, `INSERT INTO D_BackupTasks
		(id, source_ref, policy_id, policy_version, status)
		VALUES ('task-1','src-1','pol-1',1,'SUCCESS')`)
	return db
}

func seedPoint(t *testing.T, db *sql.DB, id string, createdAt time.Time) {
	t.Helper()
	mustExec(t, db, `INSERT INTO R_RecoveryPoints
		(id, source_ref, task_ref, class_type, destination_ref,
		 artifact_key, artifact_hash, artifact_size, trust_status, created_at)
		VALUES (?, 'src-1','task-1','PHYSICAL','dst-1', ?, 'hash', 100, 'CONFIRMED', ?)`,
		id, "sources/src-1/"+id+".bin", createdAt.UTC().Format("2006-01-02 15:04:05"))
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func flagsOf(t *testing.T, db *sql.DB, id string) Keep {
	t.Helper()
	var d, w, m int
	if err := db.QueryRow(
		`SELECT is_daily_keep, is_weekly_keep, is_monthly_keep FROM R_RecoveryPoints WHERE id=?`, id,
	).Scan(&d, &w, &m); err != nil {
		t.Fatal(err)
	}
	return Keep{Daily: d == 1, Weekly: w == 1, Monthly: m == 1}
}

func stateOf(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var state string
	if err := db.QueryRow(`SELECT artifact_state FROM R_RecoveryPoints WHERE id=?`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestRecalculateKeepFlags(t *testing.T) {
	db := openDB(t)
	for i := range 5 {
		seedPoint(t, db, fmt.Sprintf("pt-%d", i), at(10+i, 3))
	}

	if err := RecalculateKeepFlags(context.Background(), db, "src-1", "pol-1", 1, GFS{Daily: 2}, "UTC"); err != nil {
		t.Fatal(err)
	}

	for i := range 5 {
		id := fmt.Sprintf("pt-%d", i)
		want := i >= 3
		if got := flagsOf(t, db, id).Daily; got != want {
			t.Fatalf("%s: daily=%v, ожидалось %v", id, got, want)
		}
	}
}

// Заморозка (§10.5): источник списан, новых копий не будет — флаги фиксируются
// на момент отрыва и пересчёт их не трогает.
func TestRecalculateSkipsFrozenPoints(t *testing.T) {
	db := openDB(t)
	seedPoint(t, db, "pt-старая", at(1, 3))
	seedPoint(t, db, "pt-свежая", at(20, 3))
	mustExec(t, db, `UPDATE R_RecoveryPoints SET retention_frozen=1, is_monthly_keep=1 WHERE id='pt-старая'`)

	if err := RecalculateKeepFlags(context.Background(), db, "src-1", "pol-1", 1, GFS{Daily: 1}, "UTC"); err != nil {
		t.Fatal(err)
	}

	frozen := flagsOf(t, db, "pt-старая")
	if !frozen.Monthly {
		t.Fatal("пересчёт снял флаг с замороженной точки")
	}
	if !flagsOf(t, db, "pt-свежая").Daily {
		t.Fatal("свежая точка не удержана")
	}
}

// Смена политики не ретроактивна (§5.4, v1.21) — случай со стенда: база
// с «Классики» перешла на «Простую», и первая же копия по новой политике
// отняла у утренней точки дневной слот, а месячный и недельный пересчёт по
// схеме без месяцев снял — точку вычистили. Теперь старая линия считается по
// своей схеме и уходит, лишь когда новых копий наберётся на её окно.
func TestRecalculateKeepsOtherPolicyLines(t *testing.T) {
	db := openDB(t)
	mustExec(t, db, `INSERT INTO R_Policies
		(id, version, name, cron_schedule, timezone, method_class, retention_preset,
		 retention_gfs, verification_rules, destinations_json, channels_json)
		VALUES ('pol-1', 1, 'Классика', '0 3 * * *', 'UTC', 'PHYSICAL', 'GFS_CLASSIC',
		        '{}', '{}', '[]', '[]')`)
	mustExec(t, db, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status)
		VALUES ('task-new','src-1','pol-2',1,'SUCCESS')`)
	seedNew := func(id string, created time.Time) {
		seedPoint(t, db, id, created)
		mustExec(t, db, `UPDATE R_RecoveryPoints SET task_ref='task-new' WHERE id=?`, id)
	}
	recalc := func() {
		t.Helper()
		if err := RecalculateKeepFlags(context.Background(), db, "src-1", "pol-2", 1, PresetSimple, "UTC"); err != nil {
			t.Fatal(err)
		}
	}

	seedPoint(t, db, "pt-вчера", at(9, 3))
	seedPoint(t, db, "pt-утро", at(10, 3))
	// Флаги утренней точки по старой схеме — как их оставила её задача.
	mustExec(t, db, `UPDATE R_RecoveryPoints SET is_weekly_keep=1, is_monthly_keep=1 WHERE id='pt-утро'`)
	seedNew("pt-новая", at(10, 19))
	recalc()

	if got := flagsOf(t, db, "pt-утро"); !got.Daily || !got.Weekly || !got.Monthly {
		t.Fatalf("утренняя точка старой политики потеряла слоты: %+v", got)
	}
	if !flagsOf(t, db, "pt-новая").Daily {
		t.Fatal("копия новой политики без дневного слота")
	}
	if !flagsOf(t, db, "pt-вчера").Daily {
		t.Fatal("вчерашняя точка старой политики потеряла дневной слот в окне 7")
	}

	// Новые копии двигают окно: через 12 месяцев копий утренняя уходит по
	// своей схеме 7-4-12.
	for m := 1; m <= 12; m++ {
		seedNew(fmt.Sprintf("pt-м%d", m), time.Date(2026, time.Month(7+m), 15, 3, 0, 0, 0, time.UTC))
	}
	recalc()
	if got := flagsOf(t, db, "pt-утро"); got.Any() {
		t.Fatalf("через 12 месяцев новых копий утренняя всё ещё держится: %+v", got)
	}
}

// Схема прежней версии не читается — линию не трогаем: лучше лишняя точка,
// чем вычищенная по чужой схеме.
func TestRecalculateLeavesUnknownLines(t *testing.T) {
	db := openDB(t)
	mustExec(t, db, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status)
		VALUES ('task-new','src-1','pol-2',1,'SUCCESS')`)
	seedPoint(t, db, "pt-старая", at(1, 3))
	mustExec(t, db, `UPDATE R_RecoveryPoints SET is_monthly_keep=1 WHERE id='pt-старая'`)
	for d := 2; d <= 20; d++ {
		id := fmt.Sprintf("pt-%d", d)
		seedPoint(t, db, id, at(d, 3))
		mustExec(t, db, `UPDATE R_RecoveryPoints SET task_ref='task-new' WHERE id=?`, id)
	}
	if err := RecalculateKeepFlags(context.Background(), db, "src-1", "pol-2", 1, PresetSimple, "UTC"); err != nil {
		t.Fatal(err)
	}
	if got := flagsOf(t, db, "pt-старая"); !got.Daily || !got.Monthly {
		t.Fatalf("флаги точки неизвестной линии тронуты: %+v", got)
	}
}

func TestRecalculateRefusesUnknownTimezone(t *testing.T) {
	db := openDB(t)
	seedPoint(t, db, "pt-0", at(10, 3))
	if err := RecalculateKeepFlags(context.Background(), db, "src-1", "pol-1", 1, GFS{Daily: 1}, "Мордор/Барад-Дур"); err == nil {
		t.Fatal("неизвестная TZ принята — границы суток уехали бы молча")
	}
}

func TestSweepExpiresAndDeletes(t *testing.T) {
	db := openDB(t)
	seedPoint(t, db, "pt-жив", at(20, 3))
	seedPoint(t, db, "pt-истёк", at(1, 3))
	mustExec(t, db, `UPDATE R_RecoveryPoints SET is_daily_keep=0 WHERE id='pt-истёк'`)

	storage := &fakeStorage{manifest: sdk.StorageManifest{PluginType: "local"}}
	report, err := Sweep(context.Background(), db, fakeDestinations{byID: map[string]*fakeStorage{"dst-1": storage}})
	if err != nil {
		t.Fatal(err)
	}

	if stateOf(t, db, "pt-жив") != "ALIVE" {
		t.Fatal("удерживаемая точка истекла")
	}
	if stateOf(t, db, "pt-истёк") != "EXPIRED" {
		t.Fatal("точка без флагов не истекла")
	}
	if len(report.Deleted) != 1 || report.Deleted[0] != "pt-истёк" {
		t.Fatalf("отчёт об удалении: %+v", report)
	}
	// Артефакт и спутник уходят вместе.
	if len(storage.deleted) != 2 {
		t.Fatalf("удалено ключей %d, ожидалось 2 (артефакт + meta.yml): %v", len(storage.deleted), storage.deleted)
	}
	if storage.deleted[1] != "sources/src-1/pt-истёк.meta.yml" {
		t.Fatalf("спутник не удалён: %v", storage.deleted)
	}
}

// Ручной pin — вечный архив, ротация его не трогает (§10.5).
func TestSweepSkipsPinned(t *testing.T) {
	db := openDB(t)
	seedPoint(t, db, "pt-закреплена", at(1, 3))
	mustExec(t, db, `UPDATE R_RecoveryPoints SET is_daily_keep=0, pinned=1 WHERE id='pt-закреплена'`)

	storage := &fakeStorage{}
	if _, err := Sweep(context.Background(), db, fakeDestinations{byID: map[string]*fakeStorage{"dst-1": storage}}); err != nil {
		t.Fatal(err)
	}

	if stateOf(t, db, "pt-закреплена") != "ALIVE" {
		t.Fatal("закреплённая точка истекла")
	}
	if len(storage.deleted) != 0 {
		t.Fatalf("удалены ключи закреплённой точки: %v", storage.deleted)
	}
}

// На WORM delete не зовётся: «истёк» там — логическая отметка каталога,
// физически объект жив и из него можно восстановиться (§9.2).
func TestSweepDoesNotDeleteOnImmutable(t *testing.T) {
	db := openDB(t)
	seedPoint(t, db, "pt-истёк", at(1, 3))
	mustExec(t, db, `UPDATE R_RecoveryPoints SET is_daily_keep=0 WHERE id='pt-истёк'`)

	storage := &fakeStorage{manifest: sdk.StorageManifest{PluginType: "s3", IsImmutable: true}}
	report, err := Sweep(context.Background(), db, fakeDestinations{byID: map[string]*fakeStorage{"dst-1": storage}})
	if err != nil {
		t.Fatal(err)
	}

	if len(storage.deleted) != 0 {
		t.Fatalf("на immutable-назначении звался delete: %v", storage.deleted)
	}
	if stateOf(t, db, "pt-истёк") != "EXPIRED" {
		t.Fatal("логическое истечение на WORM не проставлено")
	}
	if len(report.KeptImmutable) != 1 {
		t.Fatalf("отчёт не отметил WORM-точку: %+v", report)
	}

	var removedAt sql.NullString
	if err := db.QueryRow(
		`SELECT artifact_removed_at FROM R_RecoveryPoints WHERE id='pt-истёк'`).Scan(&removedAt); err != nil {
		t.Fatal(err)
	}
	if removedAt.Valid {
		t.Fatal("на WORM проставлена отметка об удалении артефакта")
	}
}

// Упавшее удаление не откатывает истечение, но и не теряется: следующий проход
// повторяет попытку.
func TestSweepRetriesFailedDeletion(t *testing.T) {
	db := openDB(t)
	seedPoint(t, db, "pt-истёк", at(1, 3))
	mustExec(t, db, `UPDATE R_RecoveryPoints SET is_daily_keep=0 WHERE id='pt-истёк'`)

	storage := &fakeStorage{failNext: true}
	dests := fakeDestinations{byID: map[string]*fakeStorage{"dst-1": storage}}

	report, err := Sweep(context.Background(), db, dests)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) != 1 {
		t.Fatalf("провал удаления не попал в отчёт: %+v", report)
	}
	if stateOf(t, db, "pt-истёк") != "EXPIRED" {
		t.Fatal("истечение откатилось из-за недоступного назначения")
	}

	report, err = Sweep(context.Background(), db, dests)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) != 0 || len(report.Deleted) != 1 {
		t.Fatalf("повторный проход не добил артефакт: %+v", report)
	}

	// Третий проход уже ничего не трогает.
	report, err = Sweep(context.Background(), db, dests)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Expired) != 0 {
		t.Fatalf("вычищенная точка снова попала в проход: %+v", report)
	}
}

func TestSweepReportsUnknownDestination(t *testing.T) {
	db := openDB(t)
	seedPoint(t, db, "pt-истёк", at(1, 3))
	mustExec(t, db, `UPDATE R_RecoveryPoints SET is_daily_keep=0 WHERE id='pt-истёк'`)

	report, err := Sweep(context.Background(), db, fakeDestinations{byID: map[string]*fakeStorage{}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) != 1 {
		t.Fatalf("неизвестное назначение не отмечено в отчёте: %+v", report)
	}
}

// Оторванные точки истекают по календарю своей схемы (мастер §10.5, v1.25):
// срок вышел — флаги сняты; свежая, закреплённая и с нечитаемой схемой — нет.
func TestExpireFrozen(t *testing.T) {
	db := openDB(t)
	mustExec(t, db, `INSERT INTO R_Policies
		(id, version, name, cron_schedule, timezone, method_class, retention_preset,
		 retention_gfs, verification_rules, destinations_json, channels_json)
		VALUES ('pol-1', 1, 'Простая', '0 3 * * *', 'UTC', 'PHYSICAL', 'SIMPLE', '{}', '{}', '[]', '[]')`)
	mustExec(t, db, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status)
		VALUES ('task-x','src-1','pol-нет',1,'SUCCESS')`)
	now := at(20, 12)
	seedPoint(t, db, "pt-старая", at(10, 3)) // 10 июля + 7 дней = 17-е: срок вышел
	seedPoint(t, db, "pt-свежая", at(18, 3)) // до 25-го
	seedPoint(t, db, "pt-закреплена", at(1, 3))
	seedPoint(t, db, "pt-без-схемы", at(1, 3))
	seedPoint(t, db, "pt-не-оторвана", at(1, 3))
	mustExec(t, db, `UPDATE R_RecoveryPoints SET retention_frozen = 1 WHERE id <> 'pt-не-оторвана'`)
	mustExec(t, db, `UPDATE R_RecoveryPoints SET pinned = 1 WHERE id = 'pt-закреплена'`)
	mustExec(t, db, `UPDATE R_RecoveryPoints SET task_ref = 'task-x' WHERE id = 'pt-без-схемы'`)

	if err := ExpireFrozen(context.Background(), db, now); err != nil {
		t.Fatal(err)
	}
	for id, wantKept := range map[string]bool{
		"pt-старая": false, "pt-свежая": true, "pt-закреплена": true, "pt-без-схемы": true, "pt-не-оторвана": true,
	} {
		if got := flagsOf(t, db, id).Any(); got != wantKept {
			t.Fatalf("%s: флаги остались=%v, ожидалось %v", id, got, wantKept)
		}
	}

	// Дальше — обычный путь ротации: без флагов и без закрепления — истёк.
	if _, err := Sweep(context.Background(), db, fakeDestinations{byID: map[string]*fakeStorage{"dst-1": {}}}); err != nil {
		t.Fatal(err)
	}
	if stateOf(t, db, "pt-старая") != "EXPIRED" || stateOf(t, db, "pt-закреплена") != "ALIVE" {
		t.Fatal("после ротации: старая не истекла или закреплённая тронута")
	}
}

// Сводка ротации — одна в сутки, если удалялись файлы; сбой удаления —
// отдельный операционный алерт раз в сутки на хранилище (v1.28).
func TestRaiseRotationAlerts(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	count := func(typ string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM D_Alerts WHERE alert_type = ?`, typ).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Удалять было нечего — сводки нет.
	if err := RaiseRotationAlerts(ctx, db, SweepReport{}, at(20, 3)); err != nil {
		t.Fatal(err)
	}
	if count(AlertRotationDone) != 0 {
		t.Fatal("сводка без удалений")
	}

	seedPoint(t, db, "pt-1", at(1, 3))
	seedPoint(t, db, "pt-2", at(2, 3))
	mustExec(t, db, `UPDATE R_RecoveryPoints SET artifact_state = 'EXPIRED', artifact_removed_at = CURRENT_TIMESTAMP`)
	if err := RaiseRotationAlerts(ctx, db, SweepReport{}, at(20, 3)); err != nil {
		t.Fatal(err)
	}
	var payload string
	if err := db.QueryRow(`SELECT payload_json FROM D_Alerts WHERE alert_type = ?`, AlertRotationDone).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, `"удалено":2`) || !strings.Contains(payload, `"освобождено":200`) || !strings.Contains(payload, "Бухгалтерия") {
		t.Fatalf("сводка: %s", payload)
	}
	// Второй раз за сутки — нет.
	if err := RaiseRotationAlerts(ctx, db, SweepReport{}, at(20, 4)); err != nil {
		t.Fatal(err)
	}
	if count(AlertRotationDone) != 1 {
		t.Fatal("вторая сводка за сутки")
	}

	// Сбой удаления: операционный, раз в сутки на хранилище.
	seedPoint(t, db, "pt-3", at(3, 3))
	fail := SweepReport{Failures: map[string]error{"pt-3": errors.New("нет прав на удаление")}}
	for range 2 {
		if err := RaiseRotationAlerts(ctx, db, fail, at(20, 5)); err != nil {
			t.Fatal(err)
		}
	}
	if count(AlertRotationDeleteFailed) != 1 {
		t.Fatalf("алертов о сбое удаления: %d, ожидался 1", count(AlertRotationDeleteFailed))
	}
	if got := AlertBody(AlertRotationDeleteFailed, map[string]any{"хранилище": "Папка", "не_удалено": float64(1), "reason": "нет прав"}); got != "Папка: Не удалось удалить файлов копий: 1 — место не освобождается. нет прав" {
		t.Fatalf("текст: %q", got)
	}
}
