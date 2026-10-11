package intent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/archikon/archikon/internal/store"
)

func openStore(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return New(db), db
}

func policyEvent(id, name, action string) Event {
	payload, _ := json.Marshal(Policy{
		Name:              name,
		CronSchedule:      "0 3 * * *",
		Timezone:          "Asia/Yekaterinburg",
		MethodClass:       "PHYSICAL",
		RetentionPreset:   "GFS_CLASSIC",
		RetentionGFS:      json.RawMessage(`{"daily":7,"weekly":4,"monthly":12}`),
		VerificationRules: json.RawMessage(`{"deep_verify_days":7,"sampling":"SAMPLE"}`),
		EncryptionEnabled: true,
		Destinations:      []string{"dst-1"},
		Channels:          []string{"ch-1"},
	})
	return Event{EntityType: EntityPolicy, EntityID: id, Action: action, Payload: payload}
}

// Инв. 13: правка намерения — не UPDATE строки, а новая версия.
// Старые точки доживают по своей версии, поэтому прежнюю нельзя переписывать.
func TestPolicyUpdateAddsForwardOnlyVersion(t *testing.T) {
	s, db := openStore(t)
	ctx := context.Background()

	if _, err := s.Record(ctx, policyEvent("pol-1", "Классика", ActionCreate)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Record(ctx, policyEvent("pol-1", "Долгая", ActionUpdate)); err != nil {
		t.Fatal(err)
	}

	var versions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM R_Policies WHERE id='pol-1'`).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != 2 {
		t.Fatalf("версий %d, ожидалось 2 — правка затёрла прежнюю", versions)
	}

	var activeVersion int
	var activeName string
	if err := db.QueryRow(
		`SELECT version, name FROM R_Policies WHERE id='pol-1' AND is_active=1`,
	).Scan(&activeVersion, &activeName); err != nil {
		t.Fatalf("активная версия не одна: %v", err)
	}
	if activeVersion != 2 || activeName != "Долгая" {
		t.Fatalf("активна версия %d (%s), ожидалась 2 (Долгая)", activeVersion, activeName)
	}

	// Версия 1 осталась читаемой: на неё ссылаются снятые по ней точки.
	var oldName string
	if err := db.QueryRow(
		`SELECT name FROM R_Policies WHERE id='pol-1' AND version=1`).Scan(&oldName); err != nil {
		t.Fatal(err)
	}
	if oldName != "Классика" {
		t.Fatalf("версия 1 = %q, ожидалась Классика", oldName)
	}
}

func TestPolicyDeleteKeepsVersionsButDeactivates(t *testing.T) {
	s, db := openStore(t)
	ctx := context.Background()

	if _, err := s.Record(ctx, policyEvent("pol-1", "Классика", ActionCreate)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Record(ctx, Event{
		EntityType: EntityPolicy, EntityID: "pol-1", Action: ActionDelete,
	}); err != nil {
		t.Fatal(err)
	}

	var active, total int
	if err := db.QueryRow(
		`SELECT COALESCE(SUM(is_active),0), COUNT(*) FROM R_Policies WHERE id='pol-1'`,
	).Scan(&active, &total); err != nil {
		t.Fatal(err)
	}
	if active != 0 || total != 1 {
		t.Fatalf("активных %d из %d версий, ожидалось 0 из 1", active, total)
	}
}

// Шаблон именования валидируется при настройке политики, а не при первом бэкапе.
func TestPolicyRejectsTemplateWithoutUniqueness(t *testing.T) {
	s, _ := openStore(t)
	e := policyEvent("pol-1", "Классика", ActionCreate)

	var p Policy
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		t.Fatal(err)
	}
	p.NamingTemplate = "{base}_{date}"
	e.Payload, _ = json.Marshal(p)

	if _, err := s.Record(context.Background(), e); err == nil {
		t.Fatal("политика с неуникальным шаблоном записалась")
	}
}

// Журнал уходит в git-экспорт и в самобэкап — секретам там не место.
func TestRecordRejectsSecretsInPayload(t *testing.T) {
	s, db := openStore(t)

	_, err := s.Record(context.Background(), Event{
		EntityType: EntityDestination,
		EntityID:   "dst-1",
		Action:     ActionCreate,
		Payload:    json.RawMessage(`{"name":"S3","endpoint":{"url":"https://s3","secret_key":"AKIA..."}}`),
	})
	var secretErr *SecretInPayloadError
	if !errors.As(err, &secretErr) {
		t.Fatalf("ожидался отказ по секрету, получено %v", err)
	}

	// Отказ — до записи: журнал не должен хранить даже отвергнутое событие.
	var events int
	if err := db.QueryRow(`SELECT COUNT(*) FROM S_IntentJournal`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("в журнал попало %d событий с секретом", events)
	}
}

func TestRecordValidatesEntityAndAction(t *testing.T) {
	s, _ := openStore(t)
	ctx := context.Background()

	if _, err := s.Record(ctx, Event{EntityType: "Точка", EntityID: "x", Action: ActionCreate}); !errors.Is(err, ErrUnknownEntity) {
		t.Fatalf("ожидался ErrUnknownEntity, получено %v", err)
	}
	if _, err := s.Record(ctx, Event{EntityType: EntityMask, EntityID: "x", Action: "PATCH"}); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("ожидался ErrUnknownAction, получено %v", err)
	}
	if _, err := s.Record(ctx, Event{EntityType: EntityMask, EntityID: " ", Action: ActionCreate}); !errors.Is(err, ErrEmptyEntityID) {
		t.Fatalf("ожидался ErrEmptyEntityID, получено %v", err)
	}
}

// DR-шаг 4: намерение разворачивается на чистом инстансе из одного журнала.
func TestReplayRebuildsReadModel(t *testing.T) {
	s, db := openStore(t)
	ctx := context.Background()

	if _, err := s.Record(ctx, policyEvent("pol-1", "Классика", ActionCreate)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Record(ctx, policyEvent("pol-1", "Долгая", ActionUpdate)); err != nil {
		t.Fatal(err)
	}
	channel, _ := json.Marshal(Channel{
		Name: "Дежурный", PluginType: "telegram", SubscribedClasses: []string{"OPERATIONAL"},
	})
	if _, err := s.Record(ctx, Event{
		EntityType: EntityChannel, EntityID: "ch-1", Action: ActionCreate, Payload: channel,
	}); err != nil {
		t.Fatal(err)
	}

	// Имитация чистого инстанса: проекция снесена, журнал уцелел в самобэкапе.
	for _, table := range []string{"R_Policies", "R_NotificationChannels"} {
		if _, err := db.Exec("DELETE FROM " + table); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.Replay(ctx); err != nil {
		t.Fatal(err)
	}

	var versions, activeVersion int
	if err := db.QueryRow(
		`SELECT COUNT(*), COALESCE(MAX(CASE WHEN is_active=1 THEN version END),0)
		   FROM R_Policies WHERE id='pol-1'`).Scan(&versions, &activeVersion); err != nil {
		t.Fatal(err)
	}
	if versions != 2 || activeVersion != 2 {
		t.Fatalf("после replay версий %d, активна %d; ожидалось 2 и 2", versions, activeVersion)
	}

	var classes string
	if err := db.QueryRow(
		`SELECT subscribed_classes FROM R_NotificationChannels WHERE id='ch-1'`).Scan(&classes); err != nil {
		t.Fatalf("канал не восстановлен: %v", err)
	}
	if classes != `["OPERATIONAL"]` {
		t.Fatalf("подписки канала = %s", classes)
	}
}

func TestReplayIsIdempotent(t *testing.T) {
	s, db := openStore(t)
	ctx := context.Background()

	if _, err := s.Record(ctx, policyEvent("pol-1", "Классика", ActionCreate)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := s.Replay(ctx); err != nil {
			t.Fatal(err)
		}
	}

	var versions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM R_Policies WHERE id='pol-1'`).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != 1 {
		t.Fatalf("после трёх replay версий %d, ожидалась 1 — события применились повторно", versions)
	}

	var events int
	if err := db.QueryRow(`SELECT COUNT(*) FROM S_IntentJournal`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("replay дописал в журнал: событий %d, ожидалось 1", events)
	}
}

// Источники создаёт сканер, а не намерение: replay не должен выдумывать
// источники без координат.
func TestSourceDesiredOnlyTouchesDiscoveredSource(t *testing.T) {
	s, db := openStore(t)
	ctx := context.Background()

	payload, _ := json.Marshal(SourceDesired{Name: "Бухгалтерия", DataCategory: "PDN"})
	if _, err := s.Record(ctx, Event{
		EntityType: EntitySourceDesired, EntityID: "src-1", Action: ActionUpdate, Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}

	var sources int
	if err := db.QueryRow(`SELECT COUNT(*) FROM R_Sources`).Scan(&sources); err != nil {
		t.Fatal(err)
	}
	if sources != 0 {
		t.Fatalf("намерение создало %d источников — их создаёт сканер", sources)
	}

	// Сканер обнаружил источник — теперь намерение ложится на него.
	if _, err := db.Exec(`INSERT INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status)
		VALUES ('src-1','?','FILE','NONE','d:\\bases\\buh','LOCAL_PATH','DISCOVERED')`); err != nil {
		t.Fatal(err)
	}
	if err := s.Replay(ctx); err != nil {
		t.Fatal(err)
	}

	var name, category string
	if err := db.QueryRow(
		`SELECT name, data_category FROM R_Sources WHERE native_id='src-1'`).Scan(&name, &category); err != nil {
		t.Fatal(err)
	}
	if name != "Бухгалтерия" || category != "PDN" {
		t.Fatalf("desired-поля не применились: name=%q category=%q", name, category)
	}
}

func TestEventsReturnsChronology(t *testing.T) {
	s, _ := openStore(t)
	ctx := context.Background()

	if _, err := s.Record(ctx, policyEvent("pol-1", "Классика", ActionCreate)); err != nil {
		t.Fatal(err)
	}
	second, err := s.Record(ctx, policyEvent("pol-2", "Простая", ActionCreate))
	if err != nil {
		t.Fatal(err)
	}

	all, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].ID >= all[1].ID {
		t.Fatalf("журнал не хронологичен: %+v", all)
	}

	tail, err := s.Events(ctx, all[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail) != 1 || tail[0].ID != second {
		t.Fatalf("хвост журнала = %+v, ожидалось одно событие %d", tail, second)
	}
}

// Новая версия забирает источники политики: иначе они остались бы на
// погашенной версии, и планировщик молча перестал бы их бэкапить (мастер
// §10.4, v1.10). Источник чужой политики не трогается.
func TestPolicyVersionMovesItsSources(t *testing.T) {
	s, db := openStore(t)
	ctx := context.Background()

	for _, id := range []string{"pol-1", "pol-2"} {
		if _, err := s.Record(ctx, policyEvent(id, "Классика", ActionCreate)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status,
		 active_policy_id, active_policy_version)
		VALUES ('src-1','Бухгалтерия','CLIENT_SERVER','MSSQL','srv:1433/buh','SQL','OK','pol-1',1),
		       ('src-2','Зарплата','CLIENT_SERVER','MSSQL','srv:1433/zup','SQL','OK','pol-2',1)`); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Record(ctx, policyEvent("pol-1", "Долгая", ActionUpdate)); err != nil {
		t.Fatal(err)
	}

	version := func(source string) int {
		t.Helper()
		var v int
		if err := db.QueryRow(`SELECT active_policy_version FROM R_Sources WHERE native_id = ?`, source).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if got := version("src-1"); got != 2 {
		t.Fatalf("источник политики на версии %d, ожидалась 2", got)
	}
	if got := version("src-2"); got != 1 {
		t.Fatalf("источник чужой политики сдвинут на версию %d", got)
	}
}

// protected_since (v1.30): ставится при взятии под защиту временем события,
// смена политики и новая версия его не сбрасывают, снятие — обнуляет.
func TestProtectedSinceFollowsProtection(t *testing.T) {
	s, db := openStore(t)
	ctx := context.Background()

	for _, id := range []string{"pol-1", "pol-2"} {
		if _, err := s.Record(ctx, policyEvent(id, "Классика", ActionCreate)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status)
		VALUES ('src-1','Бухгалтерия','CLIENT_SERVER','MSSQL','srv:1433/buh','SQL','OK')`); err != nil {
		t.Fatal(err)
	}

	assign := func(policy *string, version int) int64 {
		t.Helper()
		payload, _ := json.Marshal(SourceDesired{Name: "Бухгалтерия", ActivePolicyID: policy, ActivePolicyVersion: &version})
		id, err := s.Record(ctx, Event{
			EntityType: EntitySourceDesired, EntityID: "src-1", Action: ActionUpdate, Payload: payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	since := func() sql.NullString {
		t.Helper()
		var v sql.NullString
		if err := db.QueryRow(`SELECT protected_since FROM R_Sources WHERE native_id='src-1'`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// Время события сдвинуто в прошлое: значение должно прийти из журнала.
	pol1, pol2 := "pol-1", "pol-2"
	first := assign(&pol1, 1)
	if _, err := db.Exec(`UPDATE S_IntentJournal SET event_time='2026-10-11 15:11:00' WHERE id=?`, first); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE R_Sources SET active_policy_id=NULL, active_policy_version=NULL, protected_since=NULL`); err != nil {
		t.Fatal(err)
	}
	if err := s.Replay(ctx); err != nil {
		t.Fatal(err)
	}
	got := since()
	if !got.Valid || !strings.HasPrefix(strings.Replace(got.String, "T", " ", 1), "2026-10-11 15:11:00") {
		t.Fatalf("protected_since = %+v, ожидалось время события", got)
	}

	assign(&pol2, 1)
	if _, err := s.Record(ctx, policyEvent("pol-2", "Долгая", ActionUpdate)); err != nil {
		t.Fatal(err)
	}
	if after := since(); after != got {
		t.Fatalf("смена политики сбросила отсчёт: %+v → %+v", got, after)
	}

	if _, err := s.Record(ctx, Event{EntityType: EntitySourceDesired, EntityID: "src-1", Action: ActionDelete}); err != nil {
		t.Fatal(err)
	}
	if after := since(); after.Valid {
		t.Fatalf("снятие с защиты оставило отсчёт: %+v", after)
	}
}
