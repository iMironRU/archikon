package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/plugins/local"
	"github.com/archikon/archikon/pkg/sdk"
)

func addPolicy(t *testing.T, db *sql.DB, id string, version int, cronExpr string, created time.Time, dests []string) {
	t.Helper()
	rawDests, _ := json.Marshal(dests)
	mustExec(t, db, `INSERT INTO R_Policies
		(id, version, name, is_active, cron_schedule, timezone, method_class,
		 retention_preset, retention_gfs, verification_rules, encryption_enabled,
		 naming_template, destinations_json, channels_json, created_at)
		VALUES (?,?,'Классика',1,?,'UTC','PHYSICAL','GFS_CLASSIC','{}','{}',1,
		        '{base}_{date}_{time}_{short}', ?, '[]', ?)`,
		id, version, cronExpr, string(rawDests), created.UTC().Format("2006-01-02 15:04:05"))
}

func protectSource(t *testing.T, db *sql.DB, sourceID, policyID string, version int) {
	t.Helper()
	mustExec(t, db, `UPDATE R_Sources SET active_policy_id=?, active_policy_version=? WHERE native_id=?`,
		policyID, version, sourceID)
}

func newScheduler(t *testing.T, db *sql.DB, method sdk.MethodStrategy, now time.Time) (*Scheduler, *local.Plugin) {
	t.Helper()
	storage, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &Scheduler{
		DB:           db,
		Keyring:      &memKeyring{},
		Destinations: pluginDestinations{plugin: storage},
		Methods: func(string, string) (sdk.MethodStrategy, string, error) {
			return method, "тестовый_метод", nil
		},
		Connections: func(context.Context, ProtectedSource) (sdk.ConnectionInfo, error) {
			return sdk.ConnectionInfo{}, nil
		},
		StagingDir: t.TempDir(),
		Now:        func() time.Time { return now },
	}, storage
}

type pluginDestinations struct{ plugin sdk.StoragePlugin }

func (p pluginDestinations) For(context.Context, string) (sdk.StoragePlugin, []byte, error) {
	return p.plugin, nil, nil
}

func streamingMethod(payload []byte) *producingMethod {
	return &producingMethod{
		fakeMethod: fakeMethod{
			manifest: sdk.MethodManifest{ClassType: sdk.ClassPhysical, SupportsStreaming: true},
			probe:    sdk.ProbeResult{Status: sdk.ProbeOK},
			estimate: sdk.EstimateSize{FinalBytes: int64(len(payload))},
		},
		payload: payload,
	}
}

func TestTickRunsDueSource(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 7, 14, 4, 0, 0, 0, time.UTC)
	addPolicy(t, db, "pol-1", 1, "0 3 * * *", now.Add(-48*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)

	sched, storage := newScheduler(t, db, streamingMethod([]byte("данные базы")), now)
	report, err := sched.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Started) != 1 || report.Started[0] != "src-1" {
		t.Fatalf("отчёт: %+v", report)
	}

	keys, err := storage.List(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Артефакт и спутник.
	if len(keys) != 2 {
		t.Fatalf("на назначении %v", keys)
	}
}

// Расписание отработало недавно — второй раз в тот же слот не идём.
func TestTickSkipsUntilNextSlot(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 7, 14, 4, 0, 0, 0, time.UTC)
	addPolicy(t, db, "pol-1", 1, "0 3 * * *", now.Add(-48*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)

	sched, _ := newScheduler(t, db, streamingMethod([]byte("данные")), now)
	if _, err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	report, err := sched.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Started) != 0 {
		t.Fatalf("вторая копия в том же слоте: %+v", report)
	}
	if len(report.Skipped) != 1 {
		t.Fatalf("источник не отмечен пропущенным: %+v", report)
	}
}

// Автопауза: пока источник не OK, бэкапить нечего.
func TestTickSkipsNonOKSources(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 7, 14, 4, 0, 0, 0, time.UTC)
	addPolicy(t, db, "pol-1", 1, "0 3 * * *", now.Add(-48*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)
	mustExec(t, db, `UPDATE R_Sources SET status='LOST' WHERE native_id='src-1'`)

	sched, storage := newScheduler(t, db, streamingMethod([]byte("данные")), now)
	report, err := sched.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Started) != 0 {
		t.Fatalf("задача запущена по пропавшему источнику: %+v", report)
	}
	keys, _ := storage.List(context.Background(), "", nil)
	if len(keys) != 0 {
		t.Fatalf("на назначении что-то появилось: %v", keys)
	}
}

// Упавшая задача даёт операционный алерт, а не тишину.
func TestTickAlertsOnFailure(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 7, 14, 4, 0, 0, 0, time.UTC)
	addPolicy(t, db, "pol-1", 1, "0 3 * * *", now.Add(-48*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)

	method := streamingMethod([]byte("данные"))
	method.produceErr = errors.New("СУБД оборвала соединение")
	sched, _ := newScheduler(t, db, method, now)

	report, err := sched.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failed) != 1 {
		t.Fatalf("провал не попал в отчёт: %+v", report)
	}

	var class, alertType, severity string
	if err := db.QueryRow(
		`SELECT alert_class, alert_type, severity FROM D_Alerts WHERE alert_type=?`,
		AlertBackupFailed).Scan(&class, &alertType, &severity); err != nil {
		t.Fatalf("алерт о падении не поднят: %v", err)
	}
	if class != sdk.ClassOperational || severity != sdk.SeverityHigh {
		t.Fatalf("алерт: класс=%s важность=%s", class, severity)
	}
}

// Отказ pre-flight — отдельный тип алерта: чинить надо не бэкап, а место.
func TestTickAlertsOnPreflightRefusal(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 7, 14, 4, 0, 0, 0, time.UTC)
	addPolicy(t, db, "pol-1", 1, "0 3 * * *", now.Add(-48*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)

	method := streamingMethod([]byte("данные"))
	method.fakeMethod.probe = sdk.ProbeResult{Status: sdk.ProbeDegraded, Reasons: []string{"нет прав"}}
	sched, _ := newScheduler(t, db, method, now)

	if _, err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM D_Alerts WHERE alert_type=?`, AlertPreflightRefused).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("алертов об отказе pre-flight: %d", count)
	}
}

// §11.5: алерт на отсутствие копии срабатывает по состоянию, даже если задача
// вообще не запускалась — сломанное расписание тоже ловится.
func TestTickAlertsOnMissingBackups(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 7, 14, 4, 0, 0, 0, time.UTC)
	// Расписание раз в год: задача не запустится, но копии всё равно нет.
	addPolicy(t, db, "pol-1", 1, "0 3 1 1 *", now.Add(-30*24*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)

	sched, _ := newScheduler(t, db, streamingMethod([]byte("данные")), now)
	sched.RPO = 48 * time.Hour

	report, err := sched.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.RPOAlerts) != 1 {
		t.Fatalf("тишина не замечена: %+v", report)
	}

	// Повтор на следующем тике не спамит дежурного.
	if _, err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM D_Alerts WHERE alert_type=?`, AlertNoBackupForDays).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("алертов о тишине %d — подавление не работает", count)
	}
}

// Только что взятая под защиту база ещё не «просрочена».
func TestFreshlyProtectedSourceIsNotOverdue(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 7, 14, 4, 0, 0, 0, time.UTC)
	addPolicy(t, db, "pol-1", 1, "0 3 1 1 *", now.Add(-time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)

	sched, _ := newScheduler(t, db, streamingMethod([]byte("данные")), now)
	report, err := sched.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.RPOAlerts) != 0 {
		t.Fatalf("свежий источник объявлен просроченным: %+v", report)
	}
}

// Ротация идёт тем же тиком: истёкшее вычищается без отдельного демона.
func TestTickRunsRotation(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 7, 14, 4, 0, 0, 0, time.UTC)
	addPolicy(t, db, "pol-1", 1, "0 3 * * *", now.Add(-48*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 1)
	// Копия с замороженным retention и погасшими флагами: пересчёт её не
	// трогает (§10.5), а ротация обязана добить.
	seedPoint(t, db, "pt-старая", time.Date(2024, 1, 5, 3, 0, 0, 0, time.UTC))
	mustExec(t, db, `UPDATE R_RecoveryPoints
	                    SET is_daily_keep=0, retention_frozen=1 WHERE id='pt-старая'`)

	sched, _ := newScheduler(t, db, streamingMethod([]byte("данные")), now)
	report, err := sched.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Rotation.Expired) == 0 {
		t.Fatalf("ротация не отработала: %+v", report.Rotation)
	}
	if stateOf(t, db, "pt-старая") != "EXPIRED" {
		t.Fatal("точка без флагов не истекла")
	}
}

func TestIsDue(t *testing.T) {
	now := time.Date(2026, 7, 14, 4, 0, 0, 0, time.UTC)
	src := ProtectedSource{
		CronSchedule:  "0 3 * * *",
		Timezone:      "UTC",
		PolicyCreated: now.Add(-72 * time.Hour),
	}

	due, err := IsDue(src, now)
	if err != nil || !due {
		t.Fatalf("копии не было третьи сутки, due=%v (%v)", due, err)
	}

	src.LastSuccessAt = sql.NullTime{Time: now.Add(-time.Hour), Valid: true}
	due, err = IsDue(src, now)
	if err != nil || due {
		t.Fatalf("копия снята час назад, due=%v (%v)", due, err)
	}

	src.CronSchedule = "каждый вторник"
	if _, err := IsDue(src, now); err == nil {
		t.Fatal("нечитаемое расписание принято")
	}
}

// Границы слотов — в TZ политики: ночное расписание не должно уезжать на сутки.
func TestIsDueUsesPolicyTimezone(t *testing.T) {
	ekb, err := time.LoadLocation("Asia/Yekaterinburg")
	if err != nil {
		t.Skipf("нет tzdata: %v", err)
	}
	// 23:00 UTC = 04:00 следующего дня по Екатеринбургу: слот 03:00 уже прошёл.
	now := time.Date(2026, 7, 13, 23, 0, 0, 0, time.UTC)
	src := ProtectedSource{
		CronSchedule:  "0 3 * * *",
		Timezone:      "Asia/Yekaterinburg",
		LastSuccessAt: sql.NullTime{Time: time.Date(2026, 7, 13, 3, 0, 0, 0, ekb), Valid: true},
	}

	due, err := IsDue(src, now)
	if err != nil || !due {
		t.Fatalf("слот 03:00 по TZ политики пропущен: due=%v (%v)", due, err)
	}
}

func TestLoadProtectedSourcesReadsPolicy(t *testing.T) {
	db := openDB(t)
	created := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	addPolicy(t, db, "pol-1", 1, "0 3 * * *", created, []string{"dst-1", "dst-2"})
	protectSource(t, db, "src-1", "pol-1", 1)

	sources, err := LoadProtectedSources(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 {
		t.Fatalf("источников %d", len(sources))
	}
	src := sources[0]
	if src.GFS != PresetGFS {
		t.Fatalf("схема retention %+v", src.GFS)
	}
	if len(src.Destinations) != 2 || src.Destinations[0] != "dst-1" {
		t.Fatalf("назначения %v", src.Destinations)
	}
	if !src.Encrypt || src.NamingTemplate == "" {
		t.Fatalf("политика прочитана неполно: %+v", src)
	}

	// Источник без активной политики в выборку не попадает.
	mustExec(t, db, `UPDATE R_Sources SET active_policy_id=NULL, active_policy_version=NULL WHERE native_id='src-1'`)
	sources, err = LoadProtectedSources(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 0 {
		t.Fatalf("незащищённый источник попал в выборку: %+v", sources)
	}
}

// Governance не глушится (инв. 26): подавление на него не распространяется.
func TestRaiseOnceNeverSuppressesGovernance(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	a := Alert{
		Class:    sdk.ClassGovernance,
		Type:     "COPY_DETECTED",
		Severity: sdk.SeverityHigh,
		SourceID: "src-1",
	}
	for range 3 {
		if err := RaiseOnce(ctx, db, a, time.Hour); err != nil {
			t.Fatal(err)
		}
	}

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM D_Alerts WHERE alert_class=?`, sdk.ClassGovernance).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("governance-алертов %d из 3 — их заглушили", count)
	}
}

// Упала задача по расписанию — повтор не раньше чем через час, а не на каждом
// тике; алерт об отказе — раз в сутки (v1.19).
func TestScheduleRetriesHourlyAfterFailure(t *testing.T) {
	slot := time.Date(2026, 10, 5, 3, 0, 0, 0, time.UTC)
	src := ProtectedSource{
		CronSchedule: "0 3 * * *", Timezone: "UTC",
		PolicyCreated: slot.Add(-48 * time.Hour),
		LastSuccessAt: sql.NullTime{Time: slot.Add(-24 * time.Hour), Valid: true},
		LastFailureAt: sql.NullTime{Time: slot.Add(time.Minute), Valid: true},
	}
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{slot.Add(2 * time.Minute), false},
		{slot.Add(59 * time.Minute), false},
		{slot.Add(61 * time.Minute), true},
	} {
		due, err := IsDue(src, tc.now)
		if err != nil || due != tc.want {
			t.Fatalf("в %s: пора %v (ошибка %v), ожидалось %v", tc.now.Format("15:04"), due, err, tc.want)
		}
	}
	// Упавшая задача раньше удачной копии на расписание не влияет.
	src.LastFailureAt = sql.NullTime{Time: slot.Add(-25 * time.Hour), Valid: true}
	if due, _ := IsDue(src, slot.Add(time.Minute)); !due {
		t.Fatal("старый отказ отложил слот")
	}
}

// Базу только что взяли под защиту, а политика старая (v1.30): ни алерта о
// тишине, ни немедленной «просроченной» копии — первый слот после назначения.
func TestNewSourceOnOldPolicyIsNotOverdue(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 10, 11, 15, 11, 30, 0, time.UTC)
	addPolicy(t, db, "pol-1", 2, "0 3 * * *", now.Add(-6*24*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 2)
	mustExec(t, db, `UPDATE R_Sources SET protected_since=? WHERE native_id='src-1'`,
		now.Add(-30*time.Second).Format("2006-01-02 15:04:05"))

	sched, _ := newScheduler(t, db, streamingMethod([]byte("данные")), now)
	sched.RPO = 48 * time.Hour
	report, err := sched.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.RPOAlerts) != 0 {
		t.Fatalf("только что взятая база объявлена просроченной: %+v", report)
	}
	if len(report.Started) != 0 {
		t.Fatalf("копия снята сразу, а не в слот расписания: %+v", report)
	}

	src, err := LoadProtectedSource(context.Background(), db, "src-1")
	if err != nil {
		t.Fatal(err)
	}
	next, err := NextRun(src)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 10, 12, 3, 0, 0, 0, time.UTC); !next.Equal(want) {
		t.Fatalf("первый слот %s, ожидался %s", next, want)
	}
}

// Взятая под защиту база без копий дольше RPO — тишина замечена (v1.30):
// отсчёт от взятия под защиту не прячет настоящую тишину.
func TestProtectedSourceWithoutCopiesBeyondRPOAlerts(t *testing.T) {
	db := openDB(t)
	now := time.Date(2026, 10, 11, 15, 11, 30, 0, time.UTC)
	// Расписание раз в год: задача не запустится, но копии всё равно нет.
	addPolicy(t, db, "pol-1", 2, "0 3 1 1 *", now.Add(-30*24*time.Hour), []string{"dst-1"})
	protectSource(t, db, "src-1", "pol-1", 2)
	mustExec(t, db, `UPDATE R_Sources SET protected_since=? WHERE native_id='src-1'`,
		now.Add(-72*time.Hour).Format("2006-01-02 15:04:05"))

	sched, _ := newScheduler(t, db, streamingMethod([]byte("данные")), now)
	sched.RPO = 48 * time.Hour
	report, err := sched.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.RPOAlerts) != 1 {
		t.Fatalf("тишина после взятия под защиту не замечена: %+v", report)
	}
	var payload string
	if err := db.QueryRow(`SELECT payload_json FROM D_Alerts WHERE alert_type=?`, AlertNoBackupForDays).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		t.Fatal(err)
	}
	if hours := p["часов_без_копии"]; hours != float64(72) {
		t.Fatalf("часов без копии %v, ожидалось 72 — от взятия под защиту", hours)
	}
}
