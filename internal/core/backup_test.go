package core

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/naming"
	"github.com/archikon/archikon/internal/plugins/local"
	"github.com/archikon/archikon/pkg/sdk"
)

// producingMethod — стратегия, которая действительно отдаёт данные: потоком
// либо файлом, смотря что объявила в манифесте.
type producingMethod struct {
	fakeMethod
	payload    []byte
	produceErr error
	cleanups   []string
}

func (p *producingMethod) Produce(
	_ context.Context, _ sdk.ConnectionInfo, target sdk.ProduceTarget,
) (sdk.ProduceResult, error) {
	if p.produceErr != nil {
		return sdk.ProduceResult{}, p.produceErr
	}
	if target.Writer != nil {
		n, err := target.Writer.Write(p.payload)
		return sdk.ProduceResult{BytesWritten: int64(n)}, err
	}
	if err := os.WriteFile(target.LocalPath, p.payload, 0o640); err != nil {
		return sdk.ProduceResult{}, err
	}
	return sdk.ProduceResult{BytesWritten: int64(len(p.payload))}, nil
}

func (p *producingMethod) Cleanup(_ context.Context, tempPath string) error {
	p.cleanups = append(p.cleanups, tempPath)
	return nil
}

// memKeyring — связка ключей без БД: оркестратору от неё нужно только два метода.
type memKeyring struct{ saved map[string][]byte }

func (m *memKeyring) NewDEK() ([]byte, []byte, error) {
	dek := bytes.Repeat([]byte{7}, 32)
	return dek, append([]byte("wrapped:"), dek...), nil
}

func (m *memKeyring) SavePointKeyWith(_ context.Context, _ crypto.Execer, pointID string, wrapped []byte) error {
	if m.saved == nil {
		m.saved = map[string][]byte{}
	}
	m.saved[pointID] = wrapped
	return nil
}

func backupEnv(t *testing.T, payload []byte, streaming bool) (*sql.DB, *producingMethod, *local.Plugin, BackupRequest) {
	t.Helper()
	db := openDB(t)
	// Источник из openDB уже есть; задача-заглушка там же не мешает.

	storage, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	method := &producingMethod{
		fakeMethod: fakeMethod{
			manifest: sdk.MethodManifest{
				ClassType:         sdk.ClassPhysical,
				SupportsStreaming: streaming,
			},
			probe:    sdk.ProbeResult{Status: sdk.ProbeOK},
			estimate: sdk.EstimateSize{FinalBytes: int64(len(payload)), StagingBytes: int64(len(payload))},
		},
		payload: payload,
	}

	req := BackupRequest{
		SourceRef:      "src-1",
		SourceName:     `Бухгалтерия ООО "Ромашка"`,
		Engine:         "MSSQL",
		Lineage:        "f3a9",
		Coordinate:     "srv-sql:1433/buh",
		DataCategory:   "PDN",
		PolicyID:       "pol-1",
		PolicyVersion:  1,
		PolicyName:     "Классика",
		MethodName:     "mssql_native",
		Method:         method,
		Storage:        storage,
		DestinationID:  "dst-1",
		NamingTemplate: naming.DefaultTemplate,
		StagingDir:     t.TempDir(),
		StagingFree:    1 << 30,
		GFS:            PresetGFS,
		Timezone:       "UTC",
		Encrypt:        true,
	}
	return db, method, storage, req
}

func fetchAll(t *testing.T, storage *local.Plugin, key string) []byte {
	t.Helper()
	r, err := storage.Fetch(context.Background(), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	body, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// С настоящей связкой ключей: ключ точки ссылается на точку внешним ключом,
// и задача обязана положить их вместе. Связка-заглушка в БД не пишет, поэтому
// перепутанный порядок (ключ раньше точки) прятался от тестов и ронял каждую
// шифрованную задачу в бою.
func TestRunBackupStoresPointKeyWithRealKeyring(t *testing.T) {
	payload := bytes.Repeat([]byte("данные базы "), 500)
	db, _, _, req := backupEnv(t, payload, true)
	keyring, err := crypto.Initialize(context.Background(), db, "фраза", crypto.KDFParams{N: 1 << 10, R: 8, P: 1})
	if err != nil {
		t.Fatal(err)
	}

	res, err := RunBackup(context.Background(), db, keyring, req)
	if err != nil {
		t.Fatal(err)
	}
	dek, err := keyring.PointDEK(context.Background(), res.PointID)
	if err != nil {
		t.Fatalf("ключ точки не сохранён: %v", err)
	}
	if len(dek) != 32 {
		t.Fatalf("развёрнут ключ длиной %d", len(dek))
	}
}

// lineageMethod — стратегия, которая даёт родословную (как family_guid MSSQL).
type lineageMethod struct {
	*producingMethod
	lineage string
}

func (l *lineageMethod) Manifest() sdk.MethodManifest {
	m := l.producingMethod.Manifest()
	m.ProvidesLineage = true
	return m
}

func (l *lineageMethod) ReadLineage(context.Context, sdk.ConnectionInfo) (string, error) {
	return l.lineage, nil
}

// MSSQL-база заводится без family_guid (кред на обнаружении нет). Первая
// задача — первый доступ к СУБД: родословная записывается в отпечаток и в
// meta.yml точки.
func TestFirstBackupRecordsLineage(t *testing.T) {
	db, method, storage, req := backupEnv(t, []byte("копия"), true)
	req.Lineage = req.SourceRef // самореферентна до первого бэкапа
	req.Method = &lineageMethod{producingMethod: method, lineage: "family-guid-1"}

	res, err := RunBackup(context.Background(), db, &memKeyring{}, req)
	if err != nil {
		t.Fatal(err)
	}
	var fingerprint sql.NullString
	if err := db.QueryRow(`SELECT lineage_fingerprint FROM R_Sources WHERE native_id = 'src-1'`).Scan(&fingerprint); err != nil {
		t.Fatal(err)
	}
	if fingerprint.String != "family-guid-1" {
		t.Fatalf("родословная не записана: %q", fingerprint.String)
	}
	meta, err := ParseMeta(fetchAll(t, storage, naming.MetaKey(res.Key)))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Source.Lineage != "family-guid-1" {
		t.Fatalf("в meta.yml родословная %q", meta.Source.Lineage)
	}
}

// На координате другая линия — базу затёрли мимо Архикона. Копию под
// идентичностью прежнего источника не снимаем, governance громкий (инв. 2, 7).
func TestBackupRefusesForeignLineage(t *testing.T) {
	db, method, _, req := backupEnv(t, []byte("копия"), true)
	mustExec(t, db, `UPDATE R_Sources SET lineage_fingerprint = 'family-guid-1' WHERE native_id = 'src-1'`)
	req.Method = &lineageMethod{producingMethod: method, lineage: "family-guid-ЧУЖОЙ"}

	_, err := RunBackup(context.Background(), db, &memKeyring{}, req)
	if !errors.Is(err, ErrLineageChanged) {
		t.Fatalf("чужая линия забэкаплена под нашей идентичностью: %v", err)
	}
	var points, governance int
	_ = db.QueryRow(`SELECT COUNT(*) FROM R_RecoveryPoints WHERE source_ref = 'src-1'`).Scan(&points)
	_ = db.QueryRow(`SELECT COUNT(*) FROM D_Alerts WHERE alert_class = 'GOVERNANCE' AND alert_type = ?`,
		AlertOverwriteDetected).Scan(&governance)
	if points != 0 {
		t.Fatal("точка создана несмотря на чужую линию")
	}
	if governance != 1 {
		t.Fatal("затирание мимо Архикона прошло без governance-алерта")
	}
}

func TestRunBackupStreamingCreatesPoint(t *testing.T) {
	payload := bytes.Repeat([]byte("данные базы "), 5000)
	db, _, storage, req := backupEnv(t, payload, true)

	res, err := RunBackup(context.Background(), db, &memKeyring{}, req)
	if err != nil {
		t.Fatal(err)
	}

	// Артефакт и спутник на месте.
	if fetchAll(t, storage, res.Key) == nil {
		t.Fatal("артефакт не записан")
	}
	meta, err := ParseMeta(fetchAll(t, storage, naming.MetaKey(res.Key)))
	if err != nil {
		t.Fatal(err)
	}
	// Правда о базе — в спутнике: имя файла санитизировано, здесь настоящее.
	if meta.Source.Name != req.SourceName {
		t.Fatalf("в meta.yml имя %q, ожидалось %q", meta.Source.Name, req.SourceName)
	}
	if meta.PointID != res.PointID || meta.Backup.HashSHA256 != res.Hash {
		t.Fatalf("спутник описывает другую точку: %+v", meta)
	}

	// Точка в каталоге — но ещё не подтверждена: verify не проводился.
	var trust, state string
	var metaWritten int
	if err := db.QueryRow(
		`SELECT trust_status, artifact_state, meta_yml_written FROM R_RecoveryPoints WHERE id=?`,
		res.PointID).Scan(&trust, &state, &metaWritten); err != nil {
		t.Fatal(err)
	}
	if trust != "UNCONFIRMED" || state != "ALIVE" || metaWritten != 1 {
		t.Fatalf("точка: доверие=%s состояние=%s meta=%d", trust, state, metaWritten)
	}

	// Задача закрыта успехом и ссылается на точку.
	var status string
	var pointRef sql.NullString
	if err := db.QueryRow(
		`SELECT status, created_point_ref FROM D_BackupTasks WHERE id=?`, res.TaskID,
	).Scan(&status, &pointRef); err != nil {
		t.Fatal(err)
	}
	if status != "SUCCESS" || pointRef.String != res.PointID {
		t.Fatalf("задача: статус=%s точка=%s", status, pointRef.String)
	}

	// Новая копия удерживается дневным слотом.
	if !flagsOf(t, db, res.PointID).Daily {
		t.Fatal("новой копии не проставлен дневной флаг")
	}
}

// Шифрование не опционально по факту: на назначении не должно быть открытых данных.
func TestRunBackupEncryptsArtifact(t *testing.T) {
	payload := []byte("персональные данные сотрудников")
	db, _, storage, req := backupEnv(t, payload, true)

	kr := &memKeyring{}
	res, err := RunBackup(context.Background(), db, kr, req)
	if err != nil {
		t.Fatal(err)
	}

	stored := fetchAll(t, storage, res.Key)
	if bytes.Contains(stored, payload) {
		t.Fatal("артефакт лежит открытым текстом")
	}
	if _, ok := kr.saved[res.PointID]; !ok {
		t.Fatal("ключ точки не сохранён — расшифровать артефакт будет нечем")
	}

	// И расшифровывается тем DEK, который выдала связка.
	dek, _, _ := kr.NewDEK()
	r, err := crypto.OpenReader(bytes.NewReader(stored), dek)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("расшифрованный артефакт не совпал с исходными данными")
	}
}

// Хеш и размер точки описывают то, что лежит на назначении: по ним работает
// shallow-проверка целостности.
func TestRunBackupRecordsStoredSizeAndHash(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 10_000)
	db, _, storage, req := backupEnv(t, payload, true)

	res, err := RunBackup(context.Background(), db, &memKeyring{}, req)
	if err != nil {
		t.Fatal(err)
	}

	stored := fetchAll(t, storage, res.Key)
	if int64(len(stored)) != res.Size {
		t.Fatalf("в точке размер %d, на назначении %d", res.Size, len(stored))
	}
	ok, err := storage.CheckIntegrity(context.Background(), res.Key, res.Size, nil)
	if err != nil || !ok {
		t.Fatalf("shallow-проверка не сходится: %v (%v)", ok, err)
	}
}

func TestRunBackupStagingPath(t *testing.T) {
	payload := bytes.Repeat([]byte("файловая база "), 1000)
	db, method, storage, req := backupEnv(t, payload, false)

	res, err := RunBackup(context.Background(), db, &memKeyring{}, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(fetchAll(t, storage, res.Key)) == 0 {
		t.Fatal("артефакт пуст")
	}

	// Инв. 23: Cleanup позван, временный файл не остался.
	if len(method.cleanups) == 0 {
		t.Fatal("Cleanup не вызван")
	}
	entries, err := os.ReadDir(req.StagingDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".staging") {
			t.Fatalf("временный файл остался: %s", e.Name())
		}
	}
}

// Упавшая задача не должна оставить ни точки, ни артефакта под настоящим
// ключом: недописанная копия, выглядящая как готовая, — худший исход.
func TestRunBackupFailureLeavesNothing(t *testing.T) {
	db, method, storage, req := backupEnv(t, []byte("данные"), true)
	method.produceErr = errors.New("СУБД оборвала соединение")

	res, err := RunBackup(context.Background(), db, &memKeyring{}, req)
	if err == nil {
		t.Fatal("упавшая задача завершилась успехом")
	}

	keys, err := storage.List(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("после провала на назначении осталось: %v", keys)
	}

	var points int
	if err := db.QueryRow(`SELECT COUNT(*) FROM R_RecoveryPoints WHERE task_ref=?`, res.TaskID).Scan(&points); err != nil {
		t.Fatal(err)
	}
	if points != 0 {
		t.Fatal("создана точка от упавшей задачи")
	}

	// Семафор освобождён: задача закрыта, а не осталась RUNNING навсегда.
	var status string
	if err := db.QueryRow(`SELECT status FROM D_BackupTasks WHERE id=?`, res.TaskID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" {
		t.Fatalf("статус упавшей задачи %s", status)
	}
}

// Инв. 22: вторая задача на источник не стартует, пока идёт первая.
func TestRunBackupHonoursSourceSemaphore(t *testing.T) {
	db, _, _, req := backupEnv(t, []byte("данные"), true)
	mustExec(t, db, `INSERT INTO D_BackupTasks (id, source_ref, policy_id, policy_version, status)
	                 VALUES ('занято','src-1','pol-1',1,'RUNNING')`)

	if _, err := RunBackup(context.Background(), db, &memKeyring{}, req); !errors.Is(err, ErrTaskAlreadyRunning) {
		t.Fatalf("вторая задача стартовала: %v", err)
	}
}

// Pre-flight отказывает до всякой работы: на назначении не должно появиться
// ни байта.
func TestRunBackupRefusedByPreflight(t *testing.T) {
	db, method, storage, req := backupEnv(t, []byte("данные"), true)
	method.fakeMethod.probe = sdk.ProbeResult{
		Status:  sdk.ProbeDegraded,
		Reasons: []string{"нет прав BACKUP DATABASE"},
	}

	if _, err := RunBackup(context.Background(), db, &memKeyring{}, req); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("ожидался отказ pre-flight, получено %v", err)
	}
	keys, err := storage.List(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("после отказа pre-flight на назначении: %v", keys)
	}
}

// Ключ артефакта строится по шаблону политики поверх машинного префикса.
func TestRunBackupKeyLayout(t *testing.T) {
	db, _, _, req := backupEnv(t, []byte("данные"), true)

	res, err := RunBackup(context.Background(), db, &memKeyring{}, req)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := naming.SourcesPrefix + req.SourceRef + "/"
	if !strings.HasPrefix(res.Key, wantPrefix) {
		t.Fatalf("ключ %q без машинного префикса %q", res.Key, wantPrefix)
	}
	if !strings.Contains(res.Key, naming.Short(res.PointID)) {
		t.Fatalf("в ключе %q нет гаранта уникальности", res.Key)
	}
	if filepath.Ext(res.Key) != naming.ArtifactExt {
		t.Fatalf("расширение ключа %q", res.Key)
	}
}

func TestMetaRoundTrip(t *testing.T) {
	m := Meta{
		PointID: "pt-1",
		Source:  MetaSource{NativeID: "src-1", Name: `База "Ромашка"`, Engine: "MSSQL"},
		Backup:  MetaBackup{Class: sdk.ClassPhysical, SizeBytes: 100, HashSHA256: "abc"},
	}
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	// Ключевого материала в спутнике нет и быть не может (инв. 27).
	for _, forbidden := range []string{"dek", "wrapped", "passphrase", "key:"} {
		if strings.Contains(strings.ToLower(string(raw)), forbidden) {
			t.Fatalf("в meta.yml просочилось %q:\n%s", forbidden, raw)
		}
	}

	parsed, err := ParseMeta(raw)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Source.Name != m.Source.Name || parsed.ArchikonVersion != MetaVersion {
		t.Fatalf("спутник прочитан как %+v", parsed)
	}

	if _, err := ParseMeta([]byte("source: {}\n")); err == nil {
		t.Fatal("meta.yml без point_id принят")
	}
}
