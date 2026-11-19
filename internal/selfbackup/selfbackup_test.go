package selfbackup

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/naming"
	"github.com/archikon/archikon/internal/plugins/local"
	"github.com/archikon/archikon/internal/store"
)

var testKDF = crypto.KDFParams{N: 1 << 10, R: 8, P: 1}

// env — инстанс с состоянием, ключами и назначением-папкой.
type env struct {
	db      *sql.DB
	keyring *crypto.Keyring
	storage *local.Plugin
	deps    Deps
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	keyring, err := crypto.Initialize(context.Background(), db, "секретная фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}

	storage, err := local.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	return &env{
		db:      db,
		keyring: keyring,
		storage: storage,
		deps: Deps{
			Snapshotter: store.NewSnapshot(db),
			Keyring:     keyring,
			Storage:     storage,
			StagingDir:  t.TempDir(),
		},
	}
}

// seedState кладёт в состояние что-то узнаваемое, чтобы после восстановления
// проверить, что оно вернулось.
func seedState(t *testing.T, e *env) {
	t.Helper()
	if _, err := e.db.Exec(`INSERT INTO S_IntentJournal (entity_type, entity_id, action, payload)
		VALUES ('Policy','pol-1','CREATE','{"name":"Классика"}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO R_Policies
		(id, version, name, is_active, cron_schedule, method_class, retention_preset,
		 retention_gfs, verification_rules, destinations_json, channels_json)
		VALUES ('pol-1',1,'Классика',1,'0 3 * * *','PHYSICAL','GFS_CLASSIC','{}','{}','[]','[]')`); err != nil {
		t.Fatal(err)
	}
}

// Полный круг: сняли самобэкап — восстановили из него на чистый инстанс.
func TestCreateAndRestoreRoundTrip(t *testing.T) {
	e := newEnv(t)
	seedState(t, e)
	ctx := context.Background()
	now := time.Date(2026, 7, 24, 3, 0, 0, 0, time.UTC)

	key, err := Create(ctx, e.deps, now)
	if err != nil {
		t.Fatal(err)
	}
	if key != naming.SelfBackupKey(now) {
		t.Fatalf("ключ самобэкапа %q", key)
	}

	// Архив и спутник легли в назначение под зарезервированным префиксом.
	keys, err := e.storage.List(ctx, naming.SelfPrefix, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 {
		t.Fatalf("в назначении %d объектов, ожидались архив и спутник: %v", len(keys), keys)
	}

	// Незашифрованный снимок в staging не остался.
	staged, _ := filepath.Glob(filepath.Join(e.deps.StagingDir, "*.db"))
	if len(staged) != 0 {
		t.Fatalf("незашифрованный снимок остался на диске: %v", staged)
	}

	// Восстановление на чистый инстанс: другой каталог, тот же passphrase.
	restoredPath := filepath.Join(t.TempDir(), "restored.db")
	if err := Restore(ctx, e.storage, nil, key, "секретная фраза", restoredPath); err != nil {
		t.Fatal(err)
	}

	restored, err := store.Open(restoredPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()

	// Намерение вернулось.
	var name string
	if err := restored.QueryRow(`SELECT name FROM R_Policies WHERE id='pol-1'`).Scan(&name); err != nil {
		t.Fatalf("политика не восстановлена: %v", err)
	}
	if name != "Классика" {
		t.Fatalf("политика восстановлена как %q", name)
	}

	// И ключи: тем же passphrase инстанс разблокируется поверх восстановленного
	// состояния — иначе точки нечем расшифровать.
	if _, err := crypto.Unlock(ctx, restored, "секретная фраза"); err != nil {
		t.Fatalf("восстановленное состояние не разблокируется: %v", err)
	}
}

// Круг разомкнут: расшифровать самобэкап можно, ничего не зная о содержимом
// зашифрованного дампа — только passphrase и спутник.
func TestRestoreNeedsOnlyPassphraseAndSidecar(t *testing.T) {
	e := newEnv(t)
	seedState(t, e)
	ctx := context.Background()
	now := time.Date(2026, 7, 24, 3, 0, 0, 0, time.UTC)

	key, err := Create(ctx, e.deps, now)
	if err != nil {
		t.Fatal(err)
	}

	// Восстанавливаем через ДРУГОЙ плагин, указывающий на те же файлы, — так
	// выглядит DR: у нас есть только creds назначения и passphrase, никакого
	// доступа к исходному инстансу.
	drStorage, err := local.New(e.storage.BaseDir)
	if err != nil {
		t.Fatal(err)
	}
	restoredPath := filepath.Join(t.TempDir(), "restored.db")
	if err := Restore(ctx, drStorage, nil, key, "секретная фраза", restoredPath); err != nil {
		t.Fatal(err)
	}
}

// Неверная passphrase не поднимает состояние и не оставляет обрубок.
func TestRestoreRejectsWrongPassphrase(t *testing.T) {
	e := newEnv(t)
	seedState(t, e)
	ctx := context.Background()
	now := time.Date(2026, 7, 24, 3, 0, 0, 0, time.UTC)

	key, err := Create(ctx, e.deps, now)
	if err != nil {
		t.Fatal(err)
	}

	restoredPath := filepath.Join(t.TempDir(), "restored.db")
	if err := Restore(ctx, e.storage, nil, key, "чужая фраза", restoredPath); err == nil {
		t.Fatal("восстановление прошло с неверной passphrase")
	}
	if _, err := os.Stat(restoredPath); !os.IsNotExist(err) {
		t.Fatal("после неудачи остался файл состояния")
	}
	if _, err := os.Stat(restoredPath + ".part"); !os.IsNotExist(err) {
		t.Fatal("после неудачи остался обрубок")
	}
}

// Спутник самобэкапа не должен содержать ключевого материала: соль и параметры
// KDF — не секрет, но самого ключа там быть не может.
func TestSidecarCarriesNoKeyMaterial(t *testing.T) {
	e := newEnv(t)
	seedState(t, e)
	ctx := context.Background()
	now := time.Date(2026, 7, 24, 3, 0, 0, 0, time.UTC)

	key, err := Create(ctx, e.deps, now)
	if err != nil {
		t.Fatal(err)
	}

	body, err := e.storage.Fetch(ctx, key+MetaExt, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)

	var meta Meta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.KDFSaltHex == "" || meta.SHA256 == "" {
		t.Fatal("спутник не несёт соль и хеш — DR не сможет начать")
	}
	// Грубая проверка: в спутнике не должно быть длинных бинарных полей,
	// похожих на ключ. Соль короткая (16 байт = 32 hex-символа).
	if len(meta.KDFSaltHex) > 64 {
		t.Fatalf("подозрительно длинная соль %d символов — не ключ ли это", len(meta.KDFSaltHex))
	}
}

// В списке — только архивы с дописанным спутником: восстанавливаться из
// обрубка предлагать нельзя (инв. 4).
func TestListSkipsBackupsWithoutSidecar(t *testing.T) {
	e := newEnv(t)
	seedState(t, e)
	ctx := context.Background()

	if _, err := Create(ctx, e.deps, time.Date(2026, 7, 24, 3, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	// Кладём «обрубок»: архив без спутника, как от оборванного самобэкапа.
	orphan := naming.SelfBackupKey(time.Date(2026, 7, 23, 3, 0, 0, 0, time.UTC))
	if _, err := e.storage.Put(ctx, orphan, strings.NewReader("недописанный"), nil); err != nil {
		t.Fatal(err)
	}

	available, err := List(ctx, e.storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(available) != 1 {
		t.Fatalf("в списке %d самобэкапов, ожидался 1 (обрубок скрыт): %+v", len(available), available)
	}
	if available[0].MasterFP != e.keyring.CurrentFingerprint() {
		t.Fatal("спутник не донёс отпечаток мастер-ключа")
	}
}

// Битый архив отсеивается по хешу до попытки поднять состояние.
func TestRestoreDetectsCorruption(t *testing.T) {
	e := newEnv(t)
	seedState(t, e)
	ctx := context.Background()
	now := time.Date(2026, 7, 24, 3, 0, 0, 0, time.UTC)

	key, err := Create(ctx, e.deps, now)
	if err != nil {
		t.Fatal(err)
	}

	// Портим шифротекст на назначении.
	body, _ := e.storage.Fetch(ctx, key, nil)
	raw, _ := io.ReadAll(body)
	_ = body.Close()
	raw[len(raw)/2] ^= 0xff
	_ = e.storage.Delete(ctx, key, nil)
	if _, err := e.storage.Put(ctx, key, bytesReader(raw), nil); err != nil {
		t.Fatal(err)
	}

	restoredPath := filepath.Join(t.TempDir(), "restored.db")
	if err := Restore(ctx, e.storage, nil, key, "секретная фраза", restoredPath); err == nil {
		t.Fatal("битый архив восстановился")
	}
}

// Для экрана настроек — только свежие самобэкапы, новые первыми.
func TestListNewestReturnsLatestFirst(t *testing.T) {
	env := newEnv(t)
	base := time.Date(2026, 10, 1, 3, 0, 0, 0, time.UTC)
	for i := 0; i < 4; i++ {
		if _, err := Create(context.Background(), env.deps, base.Add(time.Duration(i)*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ListNewest(context.Background(), env.storage, nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[0].CreatedAt.Equal(base.Add(72*time.Hour)) || !got[1].CreatedAt.Equal(base.Add(48*time.Hour)) {
		t.Fatalf("свежие самобэкапы: %+v", got)
	}
}

// Список для мастера DR — свежие сверху (v1.43).
//
// Хранилище отдаёт объекты в порядке имён (старые первыми), и мастер показывал
// первым самый старый самобэкап. В четыре утра это ровно тот выбор, после
// которого «восстановились» на неделю назад.
func TestListReturnsLatestFirst(t *testing.T) {
	env := newEnv(t)
	base := time.Date(2026, 10, 1, 3, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if _, err := Create(context.Background(), env.deps, base.Add(time.Duration(i)*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := List(context.Background(), env.storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("самобэкапов %d, ожидалось 3", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].CreatedAt.After(got[i-1].CreatedAt) {
			t.Fatalf("порядок не по времени: %+v", got)
		}
	}
}
