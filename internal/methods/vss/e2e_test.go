package vss

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/naming"
	"github.com/archikon/archikon/internal/onec"
	"github.com/archikon/archikon/internal/plugins/local"
	"github.com/archikon/archikon/internal/store"
	"github.com/archikon/archikon/pkg/sdk"
)

// Сквозной путь файловой базы через настоящее ядро: задача → точка → потоковая
// проверка → восстановление в новый каталог. Подменён только снимок тома —
// всё остальное (шифрование, назначение-папка, каталог, классификация) живое.

type oneDestination struct{ plugin sdk.StoragePlugin }

func (d oneDestination) For(context.Context, string) (sdk.StoragePlugin, []byte, error) {
	return d.plugin, nil, nil
}

func TestFileInfobaseFullCycle(t *testing.T) {
	ctx := context.Background()
	dir := makeInfobase(t)
	coordinate := strings.ToLower(filepath.ToSlash(dir))

	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	keyring, err := crypto.Initialize(ctx, db, "фраза", crypto.KDFParams{N: 1 << 10, R: 8, P: 1})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, connection_1c, status)
		VALUES ('src-1', 'DemoTrd', 'FILE', 'NONE', ?, 'LOCAL_PATH', ?, 'OK')`, coordinate, onec.FileConnect(dir))
	mustExec(t, db, `INSERT INTO R_Destinations (id, name, plugin_type, connection_endpoint, capabilities_json)
		VALUES ('dst-1', 'Папка', 'local', '{}', '{}')`)

	storage, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	strategy := NewWithSnapshotter(&copySnapshotter{})
	conn := connFor(dir)

	// ── Задача ──
	result, err := core.RunBackup(ctx, db, keyring, core.BackupRequest{
		SourceRef:      "src-1",
		SourceName:     "DemoTrd",
		Engine:         "NONE",
		Coordinate:     coordinate,
		DataCategory:   "PDN",
		PolicyID:       "pol-1",
		PolicyVersion:  1,
		PolicyName:     "Файловые",
		MethodName:     "vss",
		Method:         strategy,
		Storage:        storage,
		Conn:           conn,
		DestinationID:  "dst-1",
		NamingTemplate: naming.DefaultTemplate,
		StagingDir:     t.TempDir(),
		StagingFree:    1 << 30,
		GFS:            core.PresetGFS,
		Timezone:       "UTC",
		Encrypt:        true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// На назначении — шифротекст: ни сигнатуры базы, ни имён файлов.
	raw := fetch(t, storage, result.Key)
	if bytes.Contains(raw, []byte(signature)) || bytes.Contains(raw, []byte("1Cv8Log")) {
		t.Fatal("артефакт лежит на назначении открытым текстом")
	}

	// ── Проверка ──
	verifier := &core.Verifier{
		DB:           db,
		Destinations: oneDestination{plugin: storage},
		Keys:         keyring,
		Methods: func(engine, class string) (sdk.MethodStrategy, string, error) {
			return strategy, "vss", nil
		},
		Connections: func(context.Context, core.ProtectedSource) (sdk.ConnectionInfo, error) {
			return conn, nil
		},
		StagingDir: t.TempDir(),
	}
	point, err := core.LoadPoint(ctx, db, result.PointID)
	if err != nil {
		t.Fatal(err)
	}
	if point.MethodClass != sdk.ClassSnapshot {
		t.Fatalf("класс точки %s", point.MethodClass)
	}
	ok, err := verifier.ValidateRestorability(ctx, point)
	if err != nil || !ok {
		t.Fatalf("свежая копия не прошла проверку: %v %v", ok, err)
	}

	// ── Восстановление рядом: оригинал жив → это форк, и он громкий (§7, §11.2) ──
	target := filepath.Join(t.TempDir(), "DemoTrd_копия")
	restorer := &core.Restorer{
		DB: db, Destinations: verifier.Destinations, Keys: keyring,
		Methods: verifier.Methods, Connections: verifier.Connections, StagingDir: t.TempDir(),
	}
	restored, err := restorer.Run(ctx, core.RestoreRequest{
		PointID:          result.PointID,
		Initiator:        "оператор",
		TargetCoordinate: strings.ToLower(filepath.ToSlash(target)),
		TargetDatabase:   target,
		ReplacementMode:  sdk.ModeSafeNewInstance,
		IdempotencyKey:   "restore-1",
		SourceStillAlive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if restored.RecognizedType != core.RestoreFork {
		t.Fatalf("восстановление рядом с живым оригиналом признано %s", restored.RecognizedType)
	}
	if !bytes.Equal(readFile(t, filepath.Join(target, DatabaseFile)), infobaseBytes(3, 0xAB)) {
		t.Fatal("восстановленная база не совпадает с исходной")
	}
	if _, err := os.Stat(filepath.Join(target, "DoNotCopy.txt")); err == nil {
		t.Fatal("копия унесла DoNotCopy.txt оригинала")
	}
	var governance int
	if err := db.QueryRow(`SELECT COUNT(*) FROM D_Alerts WHERE alert_class = 'GOVERNANCE'`).Scan(&governance); err != nil {
		t.Fatal(err)
	}
	if governance == 0 {
		t.Fatal("копия ПДн появилась на новом месте без governance-алерта")
	}

	// ── Порча на назначении: проверка обязана снять подтверждение ──
	corrupted := append([]byte(nil), raw...)
	corrupted[len(corrupted)/2] ^= 0xFF
	if err := storage.Delete(ctx, result.Key, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Put(ctx, result.Key, bytes.NewReader(corrupted), nil); err != nil {
		t.Fatal(err)
	}
	point, _ = core.LoadPoint(ctx, db, result.PointID)
	ok, err = verifier.ValidateRestorability(ctx, point)
	if err != nil || ok {
		t.Fatalf("побитая копия: %v %v", ok, err)
	}
	if trust := trustStatus(t, db, result.PointID); trust != core.TrustUnconfirmed {
		t.Fatalf("побитая копия осталась %s", trust)
	}
}

func fetch(t *testing.T, storage *local.Plugin, key string) []byte {
	t.Helper()
	r, err := storage.Fetch(context.Background(), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func trustStatus(t *testing.T, db *sql.DB, pointID string) string {
	t.Helper()
	var trust string
	if err := db.QueryRow(`SELECT trust_status FROM R_RecoveryPoints WHERE id = ?`, pointID).Scan(&trust); err != nil {
		t.Fatal(err)
	}
	return trust
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}
