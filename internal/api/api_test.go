package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/internal/store"
	"github.com/archikon/archikon/pkg/sdk"
)

const (
	operatorToken = "оператор-токен"
	viewerToken   = "наблюдатель-токен"
	passphrase    = "секретная фраза"
)

var testKDF = crypto.KDFParams{N: 1 << 10, R: 8, P: 1}

type testEnv struct {
	db     *sql.DB
	server *Server
	http   http.Handler
	keys   *crypto.Keyring
}

func newEnv(t *testing.T, unlocked bool) *testEnv {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	keyring, err := crypto.Initialize(context.Background(), db, passphrase, testKDF)
	if err != nil {
		t.Fatal(err)
	}
	// Назначение, на которое ссылаются тестовые политики: политика с
	// несуществующим назначением отвергается при создании (v1.10).
	if _, err := db.Exec(`INSERT INTO R_Destinations
		(id, name, plugin_type, connection_endpoint, capabilities_json)
		VALUES ('dst-1','Папка','local','{}','{}')`); err != nil {
		t.Fatal(err)
	}

	instance, err := NewInstance(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if unlocked {
		instance.Adopt(keyring)
	}

	server := &Server{
		DB:       db,
		Instance: instance,
		Registry: runtime.NewRegistry(db, keyring),
		Methods:  runtime.MethodFor,
		Connections: func(context.Context, core.ProtectedSource) (sdk.ConnectionInfo, error) {
			return sdk.ConnectionInfo{}, nil
		},
		StagingDir: t.TempDir(),
		DataDir:    t.TempDir(),
		ListenAddr: "127.0.0.1:8787",
		Tokens: map[string]string{
			operatorToken: RoleOperator,
			viewerToken:   RoleViewer,
		},
	}
	return &testEnv{db: db, server: server, http: server.Handler(), keys: keyring}
}

func (e *testEnv) do(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}

	req := httptest.NewRequest(method, path, reader)
	// Запросы в тестах — как из браузера на самой машине: панель по умолчанию
	// открыта только локально, и сетевой адрес по умолчанию у httptest (192.0.2.1)
	// получал бы 403 от remoteGate. Сетевой случай проверяется отдельным тестом.
	req.RemoteAddr = "127.0.0.1:51234"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.http.ServeHTTP(rec, req)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("не разобрать ответ %s: %v", rec.Body.String(), err)
	}
	return out
}

// Режим виден без токена: клиент должен понимать, что показывать, ещё до входа.
func TestStateIsPublic(t *testing.T) {
	env := newEnv(t, false)

	rec := env.do(t, http.MethodGet, "/api/v1/state", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d", rec.Code)
	}
	if got := decode[map[string]string](t, rec)["mode"]; got != ModeLocked {
		t.Fatalf("режим %s, ожидался LOCKED", got)
	}
}

// Чистый инстанс — это RECOVERY, а не LOCKED: расшифровывать нечего,
// и предлагать passphrase бессмысленно (§12.2).
func TestCleanInstanceIsRecovery(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	instance, err := NewInstance(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if instance.Mode() != ModeRecovery {
		t.Fatalf("режим %s, ожидался RECOVERY", instance.Mode())
	}
}

// Пока ключи не развёрнуты, API закрыт: 423 (§6.2 design-doc).
func TestLockedGate(t *testing.T) {
	env := newEnv(t, false)

	rec := env.do(t, http.MethodGet, "/api/v1/catalog", operatorToken, nil)
	if rec.Code != http.StatusLocked {
		t.Fatalf("код %d, ожидался 423", rec.Code)
	}

	rec = env.do(t, http.MethodPost, "/api/v1/auth/unlock", operatorToken,
		map[string]string{"passphrase": passphrase})
	if rec.Code != http.StatusOK {
		t.Fatalf("разблокировка: код %d, тело %s", rec.Code, rec.Body)
	}

	rec = env.do(t, http.MethodGet, "/api/v1/catalog", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("после разблокировки код %d", rec.Code)
	}
}

func TestUnlockRejectsWrongPassphrase(t *testing.T) {
	env := newEnv(t, false)

	rec := env.do(t, http.MethodPost, "/api/v1/auth/unlock", operatorToken,
		map[string]string{"passphrase": "чужая"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("код %d, ожидался 401", rec.Code)
	}
	if env.server.Instance.Mode() != ModeLocked {
		t.Fatal("инстанс разблокировался чужой фразой")
	}
}

// Анонимный запрос получает 401, а не 423: заблокированность — тоже сведения.
func TestAnonymousGetsUnauthorizedNotLocked(t *testing.T) {
	env := newEnv(t, false)

	rec := env.do(t, http.MethodGet, "/api/v1/catalog", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("код %d, ожидался 401", rec.Code)
	}
}

// RBAC: наблюдатель читает, но не меняет (§12.4).
func TestViewerCannotModify(t *testing.T) {
	env := newEnv(t, true)

	rec := env.do(t, http.MethodGet, "/api/v1/sources", viewerToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("чтение наблюдателем: код %d", rec.Code)
	}

	rec = env.do(t, http.MethodPost, "/api/v1/destinations", viewerToken,
		map[string]any{"name": "Папка", "plugin_type": "local", "endpoint": map[string]string{"path": "/tmp"}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("код %d, ожидался 403", rec.Code)
	}
}

// Назначение уходит в намерение, креды — в секреты. Разделение принципиальное:
// журнал попадает в git-экспорт и самобэкап.
func TestCreateDestinationSeparatesCredentials(t *testing.T) {
	env := newEnv(t, true)

	rec := env.do(t, http.MethodPost, "/api/v1/destinations", operatorToken, map[string]any{
		"name":        "Бакет",
		"plugin_type": "local",
		"endpoint":    map[string]string{"path": t.TempDir()},
		"credentials": map[string]string{"access_key": "AKIA", "secret_key": "тайна"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("код %d, тело %s", rec.Code, rec.Body)
	}
	id := decode[map[string]string](t, rec)["id"]

	var journal string
	if err := env.db.QueryRow(
		`SELECT payload FROM S_IntentJournal WHERE entity_id = ?`, id).Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains([]byte(journal), []byte("тайна")) {
		t.Fatalf("секрет попал в журнал намерений: %s", journal)
	}

	creds, err := env.keys.Secret(context.Background(), crypto.ScopeDestination, id)
	if err != nil {
		t.Fatalf("креды не сохранены: %v", err)
	}
	if !bytes.Contains(creds, []byte("тайна")) {
		t.Fatalf("креды искажены: %s", creds)
	}

	// Назначение видно через проекцию (рядом — засеянное окружением dst-1).
	rec = env.do(t, http.MethodGet, "/api/v1/destinations", viewerToken, nil)
	found := false
	for _, d := range decode[[]map[string]any](t, rec) {
		found = found || d["id"] == id
	}
	if !found {
		t.Fatal("назначения нет в списке")
	}
}

func policyBody(name, cron string) map[string]any {
	return map[string]any{
		"name":               name,
		"cron_schedule":      cron,
		"timezone":           "UTC",
		"method_class":       "PHYSICAL",
		"retention_preset":   "GFS_CLASSIC",
		"retention_gfs":      map[string]int{"daily": 7, "weekly": 4, "monthly": 12},
		"verification_rules": map[string]any{"deep_verify_days": 7},
		"encryption_enabled": true,
		"naming_template":    "{base}_{date}_{time}_{short}",
		"destinations":       []string{"dst-1"},
		"channels":           []string{},
	}
}

// Новая версия политики не ретроактивна, и ответ обязан назвать число точек,
// доживающих по прежней схеме (§5.4).
func TestPolicyVersionReportsAffectedPoints(t *testing.T) {
	env := newEnv(t, true)

	rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, policyBody("Классика", "0 3 * * *"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("создание политики: код %d, тело %s", rec.Code, rec.Body)
	}
	policyID := decode[map[string]any](t, rec)["id"].(string)

	seedPointUnderPolicy(t, env.db, policyID)

	rec = env.do(t, http.MethodPost, "/api/v1/policies/"+policyID+"/versions", operatorToken,
		policyBody("Долгая", "0 4 * * *"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("новая версия: код %d, тело %s", rec.Code, rec.Body)
	}

	body := decode[map[string]any](t, rec)
	if body["version"].(float64) != 2 {
		t.Fatalf("версия %v", body["version"])
	}
	if body["affected_points_count"].(float64) != 1 {
		t.Fatalf("точек прежней схемы %v, ожидалась 1", body["affected_points_count"])
	}
	if body["warning"] == nil {
		t.Fatal("предупреждение не выдано: UI покажет одно, а система сделает другое")
	}
}

// Шаблон именования без гаранта уникальности отвергается при настройке.
func TestPolicyRejectsBadNamingTemplate(t *testing.T) {
	env := newEnv(t, true)

	body := policyBody("Классика", "0 3 * * *")
	body["naming_template"] = "{base}_{date}"

	rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("код %d, ожидался 400: %s", rec.Code, rec.Body)
	}
}

// Опечатка в имени поля не должна превращаться в значение по умолчанию.
func TestUnknownFieldsRejected(t *testing.T) {
	env := newEnv(t, true)

	body := policyBody("Классика", "0 3 * * *")
	body["retenton_preset"] = "SIMPLE"

	rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("код %d, ожидался 400", rec.Code)
	}
}

// Восстановление из неподтверждённой точки — 412: точка есть, но обещать
// восстановление из неё нельзя.
func TestRestoreRefusesUnverifiedPoint(t *testing.T) {
	env := newEnv(t, true)
	env.server.Jobs = &fakeJobs{}
	pointID := seedPointUnderPolicy(t, env.db, "pol-1")

	rec := env.do(t, http.MethodPost, "/api/v1/restores", operatorToken, map[string]any{
		"point_id":          pointID,
		"target_coordinate": "srv:1433/buh_test",
		"target_database":   "buh_test",
		"replacement_mode":  sdk.ModeSafeNewInstance,
		"idempotency_key":   "key-1",
	})
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("код %d, ожидался 412: %s", rec.Code, rec.Body)
	}
}

func TestRestoreRequiresKeyFields(t *testing.T) {
	env := newEnv(t, true)

	rec := env.do(t, http.MethodPost, "/api/v1/restores", operatorToken, map[string]any{
		"point_id": "",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("код %d, ожидался 400", rec.Code)
	}
}

// Решение о природе источника материализует проекцию (§5.5) и запоминается,
// чтобы повторный скан не спрашивал снова.
func TestRecognitionDecision(t *testing.T) {
	env := newEnv(t, true)
	ctx := context.Background()

	seedSource(t, env.db, "src-оригинал", "srv:1433/buh")
	seedSource(t, env.db, "src-копия", "srv2:1433/buh")
	if _, err := core.RegisterCopyCandidate(ctx, env.db, "src-копия", "src-оригинал", "DETECTED_BY_SCANNER"); err != nil {
		t.Fatal(err)
	}

	rec := env.do(t, http.MethodGet, "/api/v1/sources/pending-decisions", viewerToken, nil)
	if count := decode[map[string]any](t, rec)["count"].(float64); count != 1 {
		t.Fatalf("ожидающих решений %v", count)
	}

	rec = env.do(t, http.MethodPost, "/api/v1/sources/src-копия/recognition", operatorToken,
		map[string]any{"decision": core.DecisionKeepParked})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d, тело %s", rec.Code, rec.Body)
	}

	var role, status string
	if err := env.db.QueryRow(
		`SELECT role, status FROM R_Sources WHERE native_id='src-копия'`).Scan(&role, &status); err != nil {
		t.Fatal(err)
	}
	if role != core.RoleCopy || status != core.StatusParked {
		t.Fatalf("проекция: роль=%s статус=%s", role, status)
	}

	var remembered int
	if err := env.db.QueryRow(
		`SELECT confirmed_by_operator FROM S_CoordinateBindings WHERE native_id='src-копия'`,
	).Scan(&remembered); err != nil {
		t.Fatalf("ответ не запомнен: %v", err)
	}
	if remembered != 1 {
		t.Fatal("привязка координаты не отмечена подтверждённой оператором")
	}

	// Повторный вопрос закрыт.
	rec = env.do(t, http.MethodGet, "/api/v1/sources/pending-decisions", viewerToken, nil)
	if count := decode[map[string]any](t, rec)["count"].(float64); count != 0 {
		t.Fatalf("после ответа осталось %v вопросов", count)
	}
}

// Усыновление делает копию самостоятельной линией и ставит её под защиту.
func TestRecognitionAdoptAsFork(t *testing.T) {
	env := newEnv(t, true)
	ctx := context.Background()

	seedSource(t, env.db, "src-оригинал", "srv:1433/buh")
	seedSource(t, env.db, "src-копия", "srv2:1433/buh")
	if _, err := core.RegisterCopyCandidate(ctx, env.db, "src-копия", "src-оригинал", "DETECTED_BY_SCANNER"); err != nil {
		t.Fatal(err)
	}

	rec := env.do(t, http.MethodPost, "/api/v1/policies", operatorToken, policyBody("Классика", "0 3 * * *"))
	policyID := decode[map[string]any](t, rec)["id"].(string)

	rec = env.do(t, http.MethodPost, "/api/v1/sources/src-копия/recognition", operatorToken, map[string]any{
		"decision":              core.DecisionAdoptAsFork,
		"active_policy_id":      policyID,
		"active_policy_version": 1,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d, тело %s", rec.Code, rec.Body)
	}

	var role, status, activePolicy string
	if err := env.db.QueryRow(
		`SELECT role, status, COALESCE(active_policy_id,'') FROM R_Sources WHERE native_id='src-копия'`,
	).Scan(&role, &status, &activePolicy); err != nil {
		t.Fatal(err)
	}
	if role != core.RoleFork || status != core.StatusOK || activePolicy != policyID {
		t.Fatalf("усыновление: роль=%s статус=%s политика=%s", role, status, activePolicy)
	}
	// Назначение при усыновлении — намерение, как и «взять под защиту»
	// (инв. 13, v1.9): иначе оно не переживёт replay и не попадёт в git-экспорт.
	if n := journaledDesired(t, env.db, "src-копия"); n != 1 {
		t.Fatalf("событий SourceDesired в журнале: %d, ожидалось 1", n)
	}
}

// Несбыточная политика при усыновлении — отказ сразу (§8.5), и решение не
// проводится наполовину: копия остаётся копией, вопрос остаётся открытым.
func TestRecognitionAdoptRefusesImpossiblePolicy(t *testing.T) {
	env := newEnv(t, true)
	env.server.Methods = stubMethods
	ctx := context.Background()

	seedSource(t, env.db, "src-оригинал", "srv:1433/buh")
	seedSource(t, env.db, "src-копия", "srv2:1433/buh")
	if _, err := core.RegisterCopyCandidate(ctx, env.db, "src-копия", "src-оригинал", "DETECTED_BY_SCANNER"); err != nil {
		t.Fatal(err)
	}
	// Логическая выгрузка для MSSQL не реализована.
	policyID := createPolicy(t, env, sdk.ClassLogical, []string{"dst-1"})

	rec := env.do(t, http.MethodPost, "/api/v1/sources/src-копия/recognition", operatorToken, map[string]any{
		"decision":              core.DecisionAdoptAsFork,
		"active_policy_id":      policyID,
		"active_policy_version": 1,
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("код %d, ожидался 422: %s", rec.Code, rec.Body)
	}

	var role string
	if err := env.db.QueryRow(`SELECT role FROM R_Sources WHERE native_id='src-копия'`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role != core.RoleCopy {
		t.Fatalf("после отказа роль %s, ожидалась COPY", role)
	}
	rec = env.do(t, http.MethodGet, "/api/v1/sources/pending-decisions", viewerToken, nil)
	if count := decode[map[string]any](t, rec)["count"].(float64); count != 1 {
		t.Fatalf("после отказа вопросов %v, ожидался 1", count)
	}
	if n := journaledDesired(t, env.db, "src-копия"); n != 0 {
		t.Fatalf("отказ оставил в журнале событий: %d", n)
	}
}

// Форк без политики — законное решение: база самостоятельная, под защиту её
// берут позже обычным назначением.
func TestRecognitionAdoptWithoutPolicy(t *testing.T) {
	env := newEnv(t, true)
	ctx := context.Background()

	seedSource(t, env.db, "src-оригинал", "srv:1433/buh")
	seedSource(t, env.db, "src-копия", "srv2:1433/buh")
	if _, err := core.RegisterCopyCandidate(ctx, env.db, "src-копия", "src-оригинал", "DETECTED_BY_SCANNER"); err != nil {
		t.Fatal(err)
	}

	rec := env.do(t, http.MethodPost, "/api/v1/sources/src-копия/recognition", operatorToken,
		map[string]any{"decision": core.DecisionAdoptAsFork})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	if got := activePolicyOf(t, env.db, "src-копия"); got != "" {
		t.Fatalf("политика %q появилась сама", got)
	}
	if n := journaledDesired(t, env.db, "src-копия"); n != 0 {
		t.Fatalf("без смены политики событий в журнале: %d", n)
	}
}

// «Оставить копией» снимает политику, если она была, — тоже намерением.
func TestRecognitionKeepParkedDropsPolicy(t *testing.T) {
	env := newEnv(t, true)
	env.server.Methods = stubMethods
	ctx := context.Background()

	seedSource(t, env.db, "src-оригинал", "srv:1433/buh")
	seedSource(t, env.db, "src-копия", "srv2:1433/buh")
	policyID := createPolicy(t, env, sdk.ClassPhysical, []string{"dst-1"})
	rec := env.do(t, http.MethodPut, "/api/v1/sources/src-копия/protection", operatorToken,
		map[string]any{"policy_id": policyID, "policy_version": 1})
	if rec.Code != http.StatusOK {
		t.Fatalf("защита: код %d: %s", rec.Code, rec.Body)
	}
	if _, err := core.RegisterCopyCandidate(ctx, env.db, "src-копия", "src-оригинал", "DETECTED_BY_SCANNER"); err != nil {
		t.Fatal(err)
	}

	rec = env.do(t, http.MethodPost, "/api/v1/sources/src-копия/recognition", operatorToken,
		map[string]any{"decision": core.DecisionKeepParked})
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	if got := activePolicyOf(t, env.db, "src-копия"); got != "" {
		t.Fatalf("у припаркованной копии осталась политика %s", got)
	}
	if n := journaledDesired(t, env.db, "src-копия"); n != 2 {
		t.Fatalf("событий SourceDesired: %d, ожидалось 2 (назначение и снятие)", n)
	}
}

func journaledDesired(t *testing.T, db *sql.DB, sourceID string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM S_IntentJournal
		WHERE entity_type = 'SourceDesired' AND entity_id = ?`, sourceID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Обнаружение копии — governance-факт: данные оказались там, где их не было.
func TestCopyDetectionRaisesGovernance(t *testing.T) {
	env := newEnv(t, true)
	ctx := context.Background()

	seedSource(t, env.db, "src-оригинал", "srv:1433/buh")
	seedSource(t, env.db, "src-копия", "srv2:1433/buh")
	if _, err := core.RegisterCopyCandidate(ctx, env.db, "src-копия", "src-оригинал", "DETECTED_BY_SCANNER"); err != nil {
		t.Fatal(err)
	}

	rec := env.do(t, http.MethodGet, "/api/v1/alerts?class=GOVERNANCE", viewerToken, nil)
	alerts := decode[[]map[string]any](t, rec)
	if len(alerts) != 1 || alerts[0]["type"] != "COPY_DETECTED" {
		t.Fatalf("governance-алерты: %v", alerts)
	}
}

func seedSource(t *testing.T, db *sql.DB, id, coordinate string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status)
		VALUES (?, ?, 'CLIENT_SERVER','MSSQL', ?, 'SQL','OK')`, id, "База "+id, coordinate); err != nil {
		t.Fatal(err)
	}
}

func seedPointUnderPolicy(t *testing.T, db *sql.DB, policyID string) string {
	t.Helper()
	exec := func(query string, args ...any) {
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT OR IGNORE INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status)
		VALUES ('src-1','Бухгалтерия','CLIENT_SERVER','MSSQL','srv:1433/buh','SQL','OK')`)
	exec(`INSERT OR IGNORE INTO R_Destinations
		(id, name, plugin_type, connection_endpoint, capabilities_json)
		VALUES ('dst-1','Папка','local','{}','{}')`)
	exec(`INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status)
	      VALUES ('task-1','src-1',?,1,'SUCCESS')`, policyID)
	exec(`INSERT INTO R_RecoveryPoints
		(id, source_ref, task_ref, class_type, destination_ref, artifact_key,
		 artifact_hash, artifact_size, meta_yml_written)
		VALUES ('pt-1','src-1','task-1','PHYSICAL','dst-1','sources/src-1/pt-1.bin','hash',100,1)`)
	return "pt-1"
}
