// Package selfbackup — Архикон защищает собственное состояние (инв. 28).
//
// Основание: archikon.md §12.3, design-doc §6.2, naming §7.
//
// Сапожник с сапогами: инстанс по расписанию складывает свой SQLite в то же
// назначение, что и чужие копии, шифрует и кладёт под зарезервированный
// префикс. При катастрофе чистый бинарь поднимает состояние обратно.
//
// Тонкость, вокруг которой всё построено (§6.2): самобэкап шифруется под KEK,
// а НЕ под мастер-ключом. Мастер-ключ лежит завёрнутым внутри самого дампа —
// разворачивать им же дамп значило бы замкнуть круг. KEK выводится из
// passphrase и соли, соль кладётся в читаемый спутник. При DR: ввели creds
// (минуя envelope), нашли архив, ввели passphrase → вывели KEK из соли
// спутника → расшифровали. Ни один шаг не требует того, что заперто внутри.
package selfbackup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/naming"
	"github.com/archikon/archikon/pkg/sdk"
)

// MetaExt — спутник самобэкапа. Читается без работающего Архикона (в этом весь
// смысл): несёт соль и параметры вывода KEK, чтобы при DR было чем начать.
const MetaExt = ".meta.json"

// Meta — спутник. Секретов здесь нет: соль и параметры KDF раскрывать безопасно,
// а ключевого материала тут нет по построению.
type Meta struct {
	ArchikonVersion int              `json:"archikon_version"`
	CreatedAt       time.Time        `json:"created_at"`
	MasterFP        string           `json:"master_key_fingerprint"`
	KDFSaltHex      string           `json:"kdf_salt_hex"`
	KDFParams       crypto.KDFParams `json:"kdf_params"`
	SizeBytes       int64            `json:"size_bytes"`
	SHA256          string           `json:"sha256"` // по шифротексту: его и проверяем
}

// Snapshotter снимает консистентную копию состояния в один файл.
type Snapshotter interface {
	// SnapshotInto делает целостный снимок БД в указанный путь.
	SnapshotInto(ctx context.Context, path string) error
}

// KEKSealer — то, что самобэкапу нужно от связки ключей: срез KEK, которым
// шифруется архив и который описывает спутник (v1.11).
type KEKSealer interface {
	KEK() (crypto.KEKSnapshot, error)
}

// Deps — зависимости создания самобэкапа.
type Deps struct {
	Snapshotter Snapshotter
	Keyring     KEKSealer
	Storage     sdk.StoragePlugin
	Creds       []byte
	// StagingDir — где готовить временный снимок перед шифрованием.
	StagingDir string
}

// Create снимает состояние, шифрует под KEK и кладёт в назначение.
//
// Порядок как у обычной точки (инв. 4): сначала артефакт, спутник последним.
// Спутник — маркер завершённости; без него DR сочтёт архив недописанным и
// пропустит, а не поднимет половину состояния.
func Create(ctx context.Context, deps Deps, now time.Time) (string, error) {
	if err := os.MkdirAll(deps.StagingDir, 0o750); err != nil {
		return "", fmt.Errorf("создать каталог staging самобэкапа: %w", err)
	}
	snapshotPath := filepath.Join(deps.StagingDir, "selfbackup-"+now.UTC().Format("20060102T150405Z")+".db")
	if err := deps.Snapshotter.SnapshotInto(ctx, snapshotPath); err != nil {
		return "", err
	}
	// Снимок — это всё состояние открытым текстом. Убираем всегда, даже на
	// аварийном пути: незашифрованному дампу не место на диске.
	defer func() { _ = os.Remove(snapshotPath) }()

	// Шифр и спутник — из одного среза KEK: смена passphrase посреди
	// самобэкапа иначе развела бы их, и архив не открылся бы никакой фразой.
	kek, err := deps.Keyring.KEK()
	if err != nil {
		return "", err
	}
	// Недописанное прошлым самобэкапом, убитым посреди заливки (v1.22):
	// самобэкап один, значит, всё временное под его префиксом — брошенное.
	if sweeper, ok := deps.Storage.(sdk.PartialSweeper); ok && !deps.Storage.Manifest().IsImmutable {
		_, _ = sweeper.SweepPartials(ctx, naming.SelfPrefix, deps.Creds)
	}
	key := naming.SelfBackupKey(now)
	size, sum, err := encryptAndPut(ctx, deps, kek, snapshotPath, key)
	if err != nil {
		return "", err
	}

	meta := Meta{
		ArchikonVersion: 1,
		CreatedAt:       now.UTC(),
		MasterFP:        kek.MasterFP,
		KDFSaltHex:      hex.EncodeToString(kek.Salt),
		KDFParams:       kek.Params,
		SizeBytes:       size,
		SHA256:          sum,
	}
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		return "", fmt.Errorf("сериализовать спутник самобэкапа: %w", err)
	}
	if _, err := deps.Storage.Put(ctx, key+MetaExt, bytesReader(rawMeta), deps.Creds); err != nil {
		return "", fmt.Errorf("записать спутник самобэкапа: %w", err)
	}
	return key, nil
}

func encryptAndPut(ctx context.Context, deps Deps, kek crypto.KEKSnapshot, snapshotPath, key string) (int64, string, error) {
	snapshot, err := os.Open(snapshotPath)
	if err != nil {
		return 0, "", fmt.Errorf("открыть снимок состояния: %w", err)
	}
	defer func() { _ = snapshot.Close() }()

	pr, pw := io.Pipe()
	hasher := sha256.New()

	go func() {
		sealed, err := kek.Seal(io.MultiWriter(pw, hasher))
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(sealed, snapshot); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		// Закрытие дописывает финальный чанк — без него поток оборван.
		_ = pw.CloseWithError(sealed.Close())
	}()

	size, err := deps.Storage.Put(ctx, key, pr, deps.Creds)
	if err != nil {
		_ = pr.CloseWithError(err)
		return 0, "", fmt.Errorf("записать самобэкап: %w", err)
	}
	return size, hex.EncodeToString(hasher.Sum(nil)), nil
}

// Available — самобэкап, найденный в назначении (для DR-выбора).
type Available struct {
	Key       string
	CreatedAt time.Time
	SizeBytes int64
	MasterFP  string
}

// List перечисляет самобэкапы в назначении. Показываем только те, у кого есть
// спутник: без него архив недописан (инв. 4), и предлагать его для DR — значит
// звать восстановиться из обрубка.
// ListNewest — не больше n самых свежих самобэкапов, новые первыми.
//
// Для экрана настроек: List читает спутник каждого архива, а за год
// ежедневных это сотни запросов к назначению. Ключ несёт время в формате
// фиксированной ширины (naming.SelfBackupKey), поэтому свежие — последние по
// имени, и спутники читаются только у них.
func ListNewest(ctx context.Context, storage sdk.StoragePlugin, creds []byte, n int) ([]Available, error) {
	keys, err := storage.List(ctx, naming.SelfPrefix, creds)
	if err != nil {
		return nil, fmt.Errorf("перечислить самобэкапы: %w", err)
	}
	metas := map[string]bool{}
	for _, key := range keys {
		if strings.HasSuffix(key, MetaExt) {
			metas[strings.TrimSuffix(key, MetaExt)] = true
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))

	var out []Available
	for _, key := range keys {
		if len(out) >= n {
			break
		}
		if !metas[key] {
			continue
		}
		meta, err := fetchMeta(ctx, storage, key+MetaExt, creds)
		if err != nil {
			continue
		}
		out = append(out, Available{
			Key: key, CreatedAt: meta.CreatedAt, SizeBytes: meta.SizeBytes, MasterFP: meta.MasterFP,
		})
	}
	return out, nil
}

func List(ctx context.Context, storage sdk.StoragePlugin, creds []byte) ([]Available, error) {
	keys, err := storage.List(ctx, naming.SelfPrefix, creds)
	if err != nil {
		return nil, fmt.Errorf("перечислить самобэкапы: %w", err)
	}

	metas := map[string]bool{}
	for _, key := range keys {
		if len(key) > len(MetaExt) && key[len(key)-len(MetaExt):] == MetaExt {
			metas[key[:len(key)-len(MetaExt)]] = true
		}
	}

	var out []Available
	for _, key := range keys {
		if !metas[key] {
			continue // либо это спутник, либо архив без спутника
		}
		meta, err := fetchMeta(ctx, storage, key+MetaExt, creds)
		if err != nil {
			// Спутник есть, но не читается — пропускаем, а не роняем список:
			// другие архивы могут быть в порядке.
			continue
		}
		out = append(out, Available{
			Key: key, CreatedAt: meta.CreatedAt, SizeBytes: meta.SizeBytes, MasterFP: meta.MasterFP,
		})
	}
	// Свежие сверху: по этому списку человек выбирает, из чего поднимать
	// инстанс, а порядок хранилища (по именам объектов) к делу не относится.
	// Хранилище отдаёт старые первыми — мастер показывал первым самый старый
	// самобэкап, и «восстановиться» на неделю назад было одним нажатием.
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].Key > out[j].Key
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// Restore расшифровывает самобэкап в путь targetPath — новый файл состояния
// чистого инстанса.
//
// Проверяет хеш шифротекста до расшифровки: битый архив отсеиваем прежде, чем
// пытаться поднять из него состояние.
func Restore(
	ctx context.Context, storage sdk.StoragePlugin, creds []byte,
	key, passphrase, targetPath string,
) error {
	meta, err := fetchMeta(ctx, storage, key+MetaExt, creds)
	if err != nil {
		return err
	}
	salt, err := hex.DecodeString(meta.KDFSaltHex)
	if err != nil {
		return fmt.Errorf("разобрать соль из спутника: %w", err)
	}

	body, err := storage.Fetch(ctx, key, creds)
	if err != nil {
		return fmt.Errorf("прочитать самобэкап %s: %w", key, err)
	}
	defer func() { _ = body.Close() }()

	// Хеш считаем по шифротексту на лету: тот, кто менял бы файл, не подделает
	// AEAD-метки, но грубую порчу дешевле поймать здесь.
	hasher := sha256.New()
	plain, err := crypto.OpenUnderPassphrase(io.TeeReader(body, hasher), passphrase, salt, meta.KDFParams)
	if err != nil {
		return err
	}

	tmp := targetPath + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("создать файл состояния: %w", err)
	}
	if _, err := io.Copy(out, plain); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		// Неверная passphrase проявляется здесь: чанки не расшифровываются.
		return fmt.Errorf("расшифровать самобэкап (неверная passphrase или битый архив): %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("закрыть файл состояния: %w", err)
	}

	if got := hex.EncodeToString(hasher.Sum(nil)); got != meta.SHA256 {
		_ = os.Remove(tmp)
		return fmt.Errorf("хеш самобэкапа разошёлся: спутник %s, факт %s", meta.SHA256, got)
	}
	if err := os.Rename(tmp, targetPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("зафиксировать файл состояния: %w", err)
	}
	return nil
}

func fetchMeta(ctx context.Context, storage sdk.StoragePlugin, key string, creds []byte) (Meta, error) {
	body, err := storage.Fetch(ctx, key, creds)
	if err != nil {
		return Meta{}, fmt.Errorf("прочитать спутник %s: %w", key, err)
	}
	defer func() { _ = body.Close() }()

	raw, err := io.ReadAll(body)
	if err != nil {
		return Meta{}, fmt.Errorf("прочитать спутник %s: %w", key, err)
	}
	var meta Meta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return Meta{}, fmt.Errorf("разобрать спутник %s: %w", key, err)
	}
	return meta, nil
}

func bytesReader(b []byte) io.Reader {
	return &sliceReader{b: b}
}

type sliceReader struct {
	b   []byte
	off int
}

func (s *sliceReader) Read(p []byte) (int, error) {
	if s.off >= len(s.b) {
		return 0, io.EOF
	}
	n := copy(p, s.b[s.off:])
	s.off += n
	return n, nil
}
