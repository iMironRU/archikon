package crypto

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/archikon/archikon/internal/store"
)

// Настоящие параметры KDF считаются десятые доли секунды на каждую
// разблокировку — в тестах их десятки. Схема от параметров не зависит.
var testKDF = KDFParams{N: 1 << 10, R: 8, P: 1}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedPoint(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	exec := func(query string, args ...any) {
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT OR IGNORE INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status)
		VALUES ('src-1','База','FILE','NONE','d:\bases\buh','LOCAL_PATH','OK')`)
	exec(`INSERT OR IGNORE INTO R_Destinations
		(id, name, plugin_type, connection_endpoint, capabilities_json)
		VALUES ('dst-1','Папка','local','{}','{}')`)
	exec(`INSERT OR IGNORE INTO D_BackupTasks
		(id, source_ref, policy_id, policy_version, status)
		VALUES ('task-1','src-1','pol-1',1,'SUCCESS')`)
	exec(`INSERT INTO R_RecoveryPoints
		(id, source_ref, task_ref, class_type, destination_ref, artifact_key, artifact_hash, artifact_size)
		VALUES (?, 'src-1','task-1','PHYSICAL','dst-1', ?, 'hash', 1)`, id, "sources/src-1/"+id+".bin")
}

func TestInitializeAndUnlock(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	kr, err := Initialize(ctx, db, "секретная фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	if kr.CurrentFingerprint() == "" {
		t.Fatal("текущий мастер-ключ без отпечатка")
	}

	if _, err := Initialize(ctx, db, "другая фраза", testKDF); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("повторная инициализация прошла: %v", err)
	}

	reopened, err := Unlock(ctx, db, "секретная фраза")
	if err != nil {
		t.Fatal(err)
	}
	if reopened.CurrentFingerprint() != kr.CurrentFingerprint() {
		t.Fatal("после разблокировки текущий ключ другой")
	}
}

// Passphrase не хранится: единственная её проверка — то, что ею
// разворачивается мастер-ключ.
func TestUnlockRefusesWrongPassphrase(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	if _, err := Initialize(ctx, db, "правильная", testKDF); err != nil {
		t.Fatal(err)
	}

	if _, err := Unlock(ctx, db, "неправильная"); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("чужая passphrase принята: %v", err)
	}
}

func TestUnlockOnCleanInstance(t *testing.T) {
	// Чистый инстанс — это RECOVERY, а не LOCKED: разворачивать нечего.
	if _, err := Unlock(context.Background(), openDB(t), "любая"); !errors.Is(err, ErrNoMasterKey) {
		t.Fatalf("на чистом инстансе получено %v, ожидался ErrNoMasterKey", err)
	}
}

// Мастер-ключ на диске лежит завёрнутым, KEK не хранится нигде.
func TestMasterKeyIsNotStoredInClear(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}

	dek, _, err := kr.NewDEK()
	if err != nil {
		t.Fatal(err)
	}

	var wrapped []byte
	if err := db.QueryRow(`SELECT wrapped_key FROM S_MasterKeys WHERE is_current=1`).Scan(&wrapped); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wrapped, dek) {
		t.Fatal("в завёрнутом мастер-ключе виден ключ данных")
	}
	if len(wrapped) <= keySize {
		t.Fatalf("мастер-ключ длиной %d — похоже, лежит как есть", len(wrapped))
	}
}

// DEK живёт в регистре, а не в артефакте: иначе ротацию мастера пришлось бы
// проводить перезаписью WORM-объекта (инв. 27).
func TestPointKeyRoundTrip(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	seedPoint(t, db, "pt-1")

	dek, wrapped, err := kr.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.SavePointKey(ctx, "pt-1", wrapped); err != nil {
		t.Fatal(err)
	}

	got, err := kr.PointDEK(ctx, "pt-1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatal("развёрнутый DEK не совпал с исходным")
	}

	// И после перезапуска инстанса — тем же passphrase.
	reopened, err := Unlock(ctx, db, "фраза")
	if err != nil {
		t.Fatal(err)
	}
	got, err = reopened.PointDEK(ctx, "pt-1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatal("после разблокировки DEK точки не развернулся")
	}
}

// Ротация мастера — re-wrap ключей, а не перешифровка артефактов: старые точки
// обязаны открываться, файлы — остаться нетронутыми.
func TestRotateMasterRewrapsPointKeys(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	seedPoint(t, db, "pt-1")

	dek, wrapped, err := kr.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.SavePointKey(ctx, "pt-1", wrapped); err != nil {
		t.Fatal(err)
	}
	sealed := seal(t, dek, []byte("копия базы"))
	oldFingerprint := kr.CurrentFingerprint()

	newFingerprint, err := kr.RotateMaster(ctx, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	if newFingerprint == oldFingerprint {
		t.Fatal("ротация не сменила мастер-ключ")
	}

	var storedFingerprint string
	var storedWrapped []byte
	if err := db.QueryRow(
		`SELECT master_key_fingerprint, wrapped_dek FROM S_PointKeys WHERE point_id='pt-1'`,
	).Scan(&storedFingerprint, &storedWrapped); err != nil {
		t.Fatal(err)
	}
	if storedFingerprint != newFingerprint {
		t.Fatalf("ключ точки остался на старом мастере %s", storedFingerprint)
	}
	if bytes.Equal(storedWrapped, wrapped) {
		t.Fatal("завёрнутый DEK не изменился — re-wrap не выполнен")
	}

	// Главное: артефакт не тронут и по-прежнему открывается.
	got, err := kr.PointDEK(ctx, "pt-1")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := open(t, got, sealed)
	if err != nil {
		t.Fatalf("после ротации артефакт не расшифровывается: %v", err)
	}
	if string(plain) != "копия базы" {
		t.Fatalf("расшифровано %q", plain)
	}
}

// Старые мастер-ключи не удаляются: если re-wrap оборвался, часть DEK'ов
// осталась на предыдущем, и без него эти точки не открыть.
func TestOldMasterKeysSurviveRotation(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	seedPoint(t, db, "pt-1")

	dek, wrapped, err := kr.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	oldFingerprint := kr.CurrentFingerprint()
	// Точка, до которой re-wrap не дошёл: кладём ключ мимо регистра.
	if _, err := kr.RotateMaster(ctx, "фраза", testKDF); err != nil {
		t.Fatal(err)
	}

	var masters int
	if err := db.QueryRow(`SELECT COUNT(*) FROM S_MasterKeys`).Scan(&masters); err != nil {
		t.Fatal(err)
	}
	if masters != 2 {
		t.Fatalf("мастер-ключей %d, ожидалось 2 — прежний удалён", masters)
	}

	reopened, err := Unlock(ctx, db, "фраза")
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.UnwrapDEK(wrapped, oldFingerprint)
	if err != nil {
		t.Fatalf("DEK на прежнем мастере не развернулся: %v", err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatal("развёрнутый DEK не совпал")
	}
}

func TestUnwrapWithUnknownMaster(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	_, wrapped, err := kr.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kr.UnwrapDEK(wrapped, "0000000000000000"); !errors.Is(err, ErrUnknownMaster) {
		t.Fatalf("получено %v, ожидался ErrUnknownMaster", err)
	}
}

func TestPointDEKMissing(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kr.PointDEK(ctx, "pt-нет"); err == nil {
		t.Fatal("ключ несуществующей точки нашёлся")
	}
}

func TestFingerprintIsNotTheKey(t *testing.T) {
	key := testKey(t)
	fp := Fingerprint(key)
	if bytes.Contains([]byte(fp), key) || len(fp) >= keySize*2 {
		t.Fatalf("отпечаток %q похож на сам ключ", fp)
	}
	if Fingerprint(key) != fp {
		t.Fatal("отпечаток недетерминирован")
	}
}
