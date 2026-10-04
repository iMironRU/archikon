package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/plugins/local"
	"github.com/archikon/archikon/pkg/sdk"
)

// verifyingMethod — стратегия, чей вердикт о восстановимости задаёт тест.
type verifyingMethod struct {
	fakeMethod
	restorable  bool
	verifyErr   error
	requireFile bool
	sawPath     bool
	sawReader   bool
}

func (m *verifyingMethod) Manifest() sdk.MethodManifest {
	manifest := m.fakeMethod.Manifest()
	manifest.VerifyRequiresFile = m.requireFile
	manifest.RestoreRequiresFile = m.requireFile
	return manifest
}

func (m *verifyingMethod) ValidateRestorability(
	_ context.Context, _ sdk.ConnectionInfo, artifact sdk.ArtifactSource,
) (bool, error) {
	m.sawPath = artifact.LocalPath != ""
	m.sawReader = artifact.Reader != nil
	return m.restorable, m.verifyErr
}

type memKeys map[string][]byte

func (m memKeys) PointDEK(_ context.Context, pointID string) ([]byte, error) {
	dek, ok := m[pointID]
	if !ok {
		return nil, errors.New("ключ точки не найден")
	}
	return dek, nil
}

// verifySetup — точка с настоящим артефактом на локальном назначении.
type verifySetup struct {
	db       *sql.DB
	storage  *local.Plugin
	verifier *Verifier
	method   *verifyingMethod
	keys     memKeys
	pointID  string
	key      string
}

func newVerifySetup(t *testing.T, payload []byte, encrypt, requireFile bool) *verifySetup {
	t.Helper()
	db := openDB(t)
	storage, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	method := &verifyingMethod{
		fakeMethod: fakeMethod{
			manifest: sdk.MethodManifest{ClassType: sdk.ClassPhysical, SupportsStreaming: true},
			probe:    sdk.ProbeResult{Status: sdk.ProbeOK},
			estimate: sdk.EstimateSize{FinalBytes: int64(len(payload))},
		},
		restorable:  true,
		requireFile: requireFile,
	}

	kr := &memKeyring{}
	result, err := RunBackup(context.Background(), db, kr, BackupRequest{
		SourceRef:      "src-1",
		SourceName:     "Бухгалтерия",
		Engine:         "MSSQL",
		PolicyID:       "pol-1",
		PolicyVersion:  1,
		Method:         &producingMethod{fakeMethod: method.fakeMethod, payload: payload},
		Storage:        storage,
		DestinationID:  "dst-1",
		NamingTemplate: "{base}_{date}_{time}_{short}",
		GFS:            PresetGFS,
		Timezone:       "UTC",
		Encrypt:        encrypt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Тот же DEK, что выдала связка ключей задаче: ядро кладёт его в регистр,
	// проверка достаёт оттуда же.
	keys := memKeys{}
	if encrypt {
		keys[result.PointID] = testDEK()
		// Признак зашифрованности точка берёт из регистра ключей, а не из
		// артефакта: в самом артефакте о ключе нет ни слова (инв. 27).
		mustExec(t, db, `INSERT INTO S_PointKeys (point_id, wrapped_dek, master_key_fingerprint)
		                 VALUES (?, ?, 'тестовый')`, result.PointID, []byte("wrapped"))
	}

	return &verifySetup{
		db:      db,
		storage: storage,
		method:  method,
		keys:    keys,
		pointID: result.PointID,
		key:     result.Key,
		verifier: &Verifier{
			DB:           db,
			Destinations: pluginDestinations{plugin: storage},
			Keys:         keys,
			Methods: func(string, string) (sdk.MethodStrategy, string, error) {
				return method, "тестовый_метод", nil
			},
			Connections: func(context.Context, ProtectedSource) (sdk.ConnectionInfo, error) {
				return sdk.ConnectionInfo{}, nil
			},
			StagingDir: t.TempDir(),
		},
	}
}

func (s *verifySetup) point(t *testing.T) VerifiablePoint {
	t.Helper()
	point, err := LoadPoint(context.Background(), s.db, s.pointID)
	if err != nil {
		t.Fatal(err)
	}
	return point
}

func trustOf(t *testing.T, db *sql.DB, pointID string) string {
	t.Helper()
	var trust string
	if err := db.QueryRow(`SELECT trust_status FROM R_RecoveryPoints WHERE id=?`, pointID).Scan(&trust); err != nil {
		t.Fatal(err)
	}
	return trust
}

func restorableCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM V_Catalog WHERE restorable=1`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Свежая точка не восстановима, пока не пройдёт deep-проверку (инв. 21):
// именно verify замыкает путь «сняли → можно восстановить».
func TestDeepVerifyPromotesPoint(t *testing.T) {
	s := newVerifySetup(t, []byte("копия базы"), false, false)
	ctx := context.Background()

	if trustOf(t, s.db, s.pointID) != TrustUnconfirmed {
		t.Fatal("свежая точка сразу подтверждена")
	}
	if restorableCount(t, s.db) != 0 {
		t.Fatal("непроверенная точка попала в витрину")
	}

	ok, err := s.verifier.ValidateRestorability(ctx, s.point(t))
	if err != nil || !ok {
		t.Fatalf("проверка = %v (%v)", ok, err)
	}
	if trustOf(t, s.db, s.pointID) != TrustConfirmed {
		t.Fatal("точка не подтверждена после успешной проверки")
	}
	if restorableCount(t, s.db) != 1 {
		t.Fatal("подтверждённая точка не попала в витрину")
	}
}

// Обратимость: подтверждённая точка, провалившая перепроверку, уходит из
// витрины и поднимает громкий алерт — на неё кто-то рассчитывал.
func TestVerifyRegressionDemotesAndAlerts(t *testing.T) {
	s := newVerifySetup(t, []byte("копия базы"), false, false)
	ctx := context.Background()

	if _, err := s.verifier.ValidateRestorability(ctx, s.point(t)); err != nil {
		t.Fatal(err)
	}

	s.method.restorable = false
	ok, err := s.verifier.ValidateRestorability(ctx, s.point(t))
	if err != nil || ok {
		t.Fatalf("провал проверки не зафиксирован: %v (%v)", ok, err)
	}
	if trustOf(t, s.db, s.pointID) != TrustUnconfirmed {
		t.Fatal("точка осталась подтверждённой после провала")
	}
	if restorableCount(t, s.db) != 0 {
		t.Fatal("непроверенная точка осталась в витрине")
	}

	var class, severity string
	if err := s.db.QueryRow(
		`SELECT alert_class, severity FROM D_Alerts WHERE alert_type=?`, AlertVerifyRegression,
	).Scan(&class, &severity); err != nil {
		t.Fatalf("алерт о регрессии не поднят: %v", err)
	}
	if severity != sdk.SeverityHigh {
		t.Fatalf("важность регрессии %s: единственная рабочая копия могла перестать быть рабочей", severity)
	}
}

// Пропавший артефакт снимает подтверждение сразу: обещать восстановление
// из того, чего нет, нельзя ни секунды.
func TestShallowCheckCatchesMissingArtifact(t *testing.T) {
	s := newVerifySetup(t, []byte("копия базы"), false, false)
	ctx := context.Background()
	if _, err := s.verifier.ValidateRestorability(ctx, s.point(t)); err != nil {
		t.Fatal(err)
	}

	if err := s.storage.Delete(ctx, s.key, nil); err != nil {
		t.Fatal(err)
	}

	ok, err := s.verifier.CheckIntegrity(ctx, s.point(t))
	if err != nil || ok {
		t.Fatalf("пропажа не замечена: %v (%v)", ok, err)
	}
	if trustOf(t, s.db, s.pointID) != TrustUnconfirmed {
		t.Fatal("точка с пропавшим артефактом осталась подтверждённой")
	}
}

// Порча артефакта не должна пройти незамеченной: шифрование даёт метки
// подлинности, и подменённый чанк не расшифруется.
func TestTamperedArtifactFailsVerification(t *testing.T) {
	payload := make([]byte, 4096)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	s := newVerifySetup(t, payload, true, true)
	ctx := context.Background()

	if ok, err := s.verifier.ValidateRestorability(ctx, s.point(t)); err != nil || !ok {
		t.Fatalf("исходная проверка = %v (%v)", ok, err)
	}

	// Портим байт в середине артефакта прямо на назначении.
	corrupt(t, s.storage, s.key)

	ok, err := s.verifier.ValidateRestorability(ctx, s.point(t))
	if err != nil || ok {
		t.Fatalf("порча не поймана: %v (%v)", ok, err)
	}
	if trustOf(t, s.db, s.pointID) != TrustUnconfirmed {
		t.Fatal("побитая точка осталась подтверждённой")
	}
}

// Потоковая стратегия читает сколько ей нужно и отвечает «восстановима» —
// а порчу ловит ядро: дочитывает поток и сверяет хеш. Без этого побитая копия
// без шифрования (или с порчей там, куда стратегия не заглянула) получала бы
// подтверждение.
func TestStreamingVerifyCatchesTamperingStrategyMissed(t *testing.T) {
	for _, encrypt := range []bool{false, true} {
		payload := make([]byte, 64<<10)
		if _, err := rand.Read(payload); err != nil {
			t.Fatal(err)
		}
		s := newVerifySetup(t, payload, encrypt, false)
		ctx := context.Background()

		if ok, err := s.verifier.ValidateRestorability(ctx, s.point(t)); err != nil || !ok {
			t.Fatalf("шифрование=%v: исходная проверка = %v (%v)", encrypt, ok, err)
		}

		corrupt(t, s.storage, s.key)

		// Стратегия поток не читает вовсе и говорит «да».
		ok, err := s.verifier.ValidateRestorability(ctx, s.point(t))
		if err != nil || ok {
			t.Fatalf("шифрование=%v: порча не поймана: %v (%v)", encrypt, ok, err)
		}
		if trustOf(t, s.db, s.pointID) != TrustUnconfirmed {
			t.Fatalf("шифрование=%v: побитая точка осталась подтверждённой", encrypt)
		}
	}
}

// Манифест решает, как отдать артефакт: RESTORE VERIFYONLY читает файл,
// а не поток, и стейджит его ядро.
func TestVerifyRespectsRequiresFile(t *testing.T) {
	ctx := context.Background()

	needsFile := newVerifySetup(t, []byte("копия"), false, true)
	if _, err := needsFile.verifier.ValidateRestorability(ctx, needsFile.point(t)); err != nil {
		t.Fatal(err)
	}
	if !needsFile.method.sawPath || needsFile.method.sawReader {
		t.Fatal("стратегии, требующей файл, отдали поток")
	}

	streams := newVerifySetup(t, []byte("копия"), false, false)
	if _, err := streams.verifier.ValidateRestorability(ctx, streams.point(t)); err != nil {
		t.Fatal(err)
	}
	if streams.method.sawPath || !streams.method.sawReader {
		t.Fatal("потоковой стратегии зря сматериализовали файл")
	}
}

// placingMethod — стратегия, чей файл читает внешняя система (как SQL Server
// при RESTORE VERIFYONLY): артефакт должен лечь в её каталог.
type placingMethod struct {
	*verifyingMethod
	dir     string
	sawPath string
}

func (p *placingMethod) ArtifactDir(context.Context, sdk.ConnectionInfo) (string, error) {
	return p.dir, nil
}

func (p *placingMethod) ValidateRestorability(
	ctx context.Context, conn sdk.ConnectionInfo, artifact sdk.ArtifactSource,
) (bool, error) {
	p.sawPath = artifact.LocalPath
	if _, err := os.Stat(artifact.LocalPath); err != nil {
		return false, err
	}
	return p.verifyingMethod.ValidateRestorability(ctx, conn, artifact)
}

// Файл копии кладётся туда, где его увидит тот, кто будет его читать, — и
// убирается после проверки (инв. 23).
func TestVerifyPlacesArtifactWhereStrategyAsks(t *testing.T) {
	s := newVerifySetup(t, []byte("копия для SQL Server"), true, true)
	placer := &placingMethod{verifyingMethod: s.method, dir: t.TempDir()}
	s.verifier.Methods = func(string, string) (sdk.MethodStrategy, string, error) {
		return placer, "тестовый_метод", nil
	}

	ok, err := s.verifier.ValidateRestorability(context.Background(), s.point(t))
	if err != nil || !ok {
		t.Fatalf("проверка = %v (%v)", ok, err)
	}
	if filepath.Dir(placer.sawPath) != placer.dir {
		t.Fatalf("артефакт лёг в %s, а стратегия просила %s", placer.sawPath, placer.dir)
	}
	if _, err := os.Stat(placer.sawPath); !os.IsNotExist(err) {
		t.Fatal("сматериализованная копия не убрана после проверки")
	}
}

// Недоступная СУБД — не приговор копии: витрину нельзя ронять из-за сети.
func TestVerifyErrorDoesNotDemote(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	ctx := context.Background()
	if _, err := s.verifier.ValidateRestorability(ctx, s.point(t)); err != nil {
		t.Fatal(err)
	}

	s.method.verifyErr = errors.New("СУБД недоступна")
	if _, err := s.verifier.ValidateRestorability(ctx, s.point(t)); err == nil {
		t.Fatal("ошибка вызова проглочена")
	}
	if trustOf(t, s.db, s.pointID) != TrustConfirmed {
		t.Fatal("точка потеряла подтверждение из-за недоступной СУБД")
	}
}

// Deep гоняется выборочно: недавно проверенные в проход не попадают.
func TestPassPicksOnlyStalePoints(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	ctx := context.Background()
	now := time.Now().UTC()
	s.verifier.Now = func() time.Time { return now }

	report, err := s.verifier.Pass(ctx, 7*24*time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Confirmed) != 1 {
		t.Fatalf("первый проход: %+v", report)
	}

	report, err = s.verifier.Pass(ctx, 7*24*time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Checked) != 0 {
		t.Fatalf("только что проверенная точка снова попала в проход: %+v", report)
	}

	// Прошла неделя — пора перепроверить.
	s.verifier.Now = func() time.Time { return now.Add(8 * 24 * time.Hour) }
	report, err = s.verifier.Pass(ctx, 7*24*time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Checked) != 1 {
		t.Fatalf("устаревшая проверка не возобновлена: %+v", report)
	}
}

func TestPassReportsRegression(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	ctx := context.Background()
	if _, err := s.verifier.ValidateRestorability(ctx, s.point(t)); err != nil {
		t.Fatal(err)
	}

	s.method.restorable = false
	report, err := s.verifier.Pass(ctx, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Regressed) != 1 {
		t.Fatalf("регрессия не попала в отчёт: %+v", report)
	}
}

// Зашифрованная точка проверяется целиком: fetch → расшифровка → стратегия.
func TestVerifyDecryptsEncryptedPoint(t *testing.T) {
	s := newVerifySetup(t, []byte("персональные данные"), true, true)
	ctx := context.Background()

	if len(s.keys) != 1 {
		t.Fatalf("ключ точки не сохранён: %v", s.keys)
	}
	ok, err := s.verifier.ValidateRestorability(ctx, s.point(t))
	if err != nil || !ok {
		t.Fatalf("зашифрованная точка не проверилась: %v (%v)", ok, err)
	}

	// Без ключа точка не открывается — это и есть смысл envelope.
	delete(s.keys, s.pointID)
	if ok, err := s.verifier.ValidateRestorability(ctx, s.point(t)); err != nil || ok {
		t.Fatalf("точка проверилась без ключа: %v (%v)", ok, err)
	}
}

// testDEK — ключ, который memKeyring выдаёт задаче.
func testDEK() []byte { return bytes.Repeat([]byte{7}, 32) }

// corrupt портит байт в середине артефакта прямо на назначении — так выглядит
// битый сектор или подмена файла в бакете.
func corrupt(t *testing.T, storage *local.Plugin, key string) {
	t.Helper()
	ctx := context.Background()

	body, err := storage.Fetch(ctx, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xff

	if err := storage.Delete(ctx, key, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Put(ctx, key, bytes.NewReader(raw), nil); err != nil {
		t.Fatal(err)
	}
}

var _ PointKeys = memKeys{}
