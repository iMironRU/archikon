package crypto

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"golang.org/x/crypto/scrypt"
)

// KDFParams — параметры вывода KEK из passphrase. Хранятся рядом с каждым
// мастер-ключом: подняв их со временем, старые записи должны остаться
// разворачиваемыми.
type KDFParams struct {
	N int `json:"n"`
	R int `json:"r"`
	P int `json:"p"`
}

// DefaultKDF подобран под серверный старт: около сотни миллисекунд и 64 МиБ
// памяти на попытку. Дороже — заметно для оператора при каждой разблокировке,
// дешевле — дешевле и для перебора.
var DefaultKDF = KDFParams{N: 1 << 16, R: 8, P: 1}

var (
	ErrNoMasterKey     = errors.New("мастер-ключ не создан: инстанс ещё не инициализирован")
	ErrWrongPassphrase = errors.New("неверная passphrase")
	ErrLocked          = errors.New("ключи не развёрнуты: инстанс в режиме LOCKED")
	ErrUnknownMaster   = errors.New("DEK завёрнут неизвестным мастер-ключом")
	ErrAlreadyExists   = errors.New("мастер-ключ уже существует")
)

// Keyring — развёрнутый ключевой материал инстанса. Живёт только в памяти:
// на диске лежат мастер-ключи, завёрнутые в KEK, а сам KEK не хранится нигде.
//
// Держим все мастер-ключи, а не только текущий: DEK'и, до которых re-wrap ещё
// не дошёл, завёрнуты предыдущими, и без них точка не расшифруется.
type Keyring struct {
	db      *sql.DB
	masters map[string][]byte // отпечаток → мастер-ключ
	current string

	// KEK текущего мастера и параметры его вывода. Нужны самобэкапу: он
	// шифруется под KEK, а не под мастер-ключом. Причина — DR: мастер-ключ
	// лежит завёрнутым ВНУТРИ самобэкапа, и разворачивать им же самобэкап
	// значило бы замкнуть круг. KEK выводится из passphrase и соли, а соль
	// кладётся в читаемый спутник — так круг размыкается.
	kek       []byte
	kekSalt   []byte
	kekParams KDFParams
	// kekMu — KEK меняется на ходу сменой passphrase, а самобэкап читает его
	// из своей горутины (v1.11).
	kekMu sync.RWMutex
}

// Initialize создаёт первый мастер-ключ инстанса.
func Initialize(ctx context.Context, db *sql.DB, passphrase string, params KDFParams) (*Keyring, error) {
	var existing int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM S_MasterKeys`).Scan(&existing); err != nil {
		return nil, fmt.Errorf("проверить мастер-ключи: %w", err)
	}
	if existing > 0 {
		return nil, ErrAlreadyExists
	}

	master := make([]byte, keySize)
	if _, err := rand.Read(master); err != nil {
		return nil, fmt.Errorf("сгенерировать мастер-ключ: %w", err)
	}
	fingerprint, kek, salt, used, err := storeMaster(ctx, db, master, passphrase, params)
	if err != nil {
		return nil, err
	}

	return &Keyring{
		db:        db,
		masters:   map[string][]byte{fingerprint: master},
		current:   fingerprint,
		kek:       kek,
		kekSalt:   salt,
		kekParams: used,
	}, nil
}

// Unlock разворачивает мастер-ключи по passphrase: переход LOCKED → NORMAL.
func Unlock(ctx context.Context, db *sql.DB, passphrase string) (*Keyring, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT fingerprint, wrapped_key, kdf_salt, kdf_params, is_current FROM S_MasterKeys`)
	if err != nil {
		return nil, fmt.Errorf("прочитать мастер-ключи: %w", err)
	}
	defer rows.Close()

	kr := &Keyring{db: db, masters: map[string][]byte{}}
	for rows.Next() {
		var (
			fingerprint string
			wrapped     []byte
			salt        []byte
			rawParams   string
			isCurrent   int
		)
		if err := rows.Scan(&fingerprint, &wrapped, &salt, &rawParams, &isCurrent); err != nil {
			return nil, fmt.Errorf("разобрать мастер-ключ: %w", err)
		}

		var params KDFParams
		if err := json.Unmarshal([]byte(rawParams), &params); err != nil {
			return nil, fmt.Errorf("разобрать параметры KDF ключа %s: %w", fingerprint, err)
		}
		kek, err := deriveKEK(passphrase, salt, params)
		if err != nil {
			return nil, err
		}
		master, err := unwrap(kek, wrapped)
		if err != nil {
			// Разворачивание — единственная проверка passphrase: отдельного
			// «пароля» на диске нет, есть только то, что им расшифровывается.
			return nil, ErrWrongPassphrase
		}

		kr.masters[fingerprint] = master
		if isCurrent == 1 {
			kr.current = fingerprint
			kr.kek, kr.kekSalt, kr.kekParams = kek, salt, params
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("прочитать мастер-ключи: %w", err)
	}
	if len(kr.masters) == 0 {
		return nil, ErrNoMasterKey
	}
	if kr.current == "" {
		return nil, errors.New("ни один мастер-ключ не помечен текущим")
	}
	return kr, nil
}

// CurrentFingerprint — отпечаток мастер-ключа, которым заворачиваются новые DEK.
func (k *Keyring) CurrentFingerprint() string { return k.current }

// KEKSnapshot — KEK текущего мастера вместе с тем, из чего он выведен.
//
// Самобэкап шифруется под KEK, а не под мастер-ключом: мастер-ключ лежит
// завёрнутым внутри самобэкапа, и разворачивать им же самобэкап нельзя (круг).
// Соль и параметры кладутся в читаемый спутник, и при DR KEK выводится заново
// из passphrase.
//
// Всё одним срезом (v1.11): шифр и спутник, взятые разными вызовами, смена
// passphrase между ними развела бы — архив не открылся бы никакой фразой.
type KEKSnapshot struct {
	Key      []byte
	Salt     []byte
	Params   KDFParams
	MasterFP string
}

// Seal шифрует поток под этим KEK.
func (s KEKSnapshot) Seal(w io.Writer) (io.WriteCloser, error) {
	if s.Key == nil {
		return nil, ErrLocked
	}
	return SealWriter(w, s.Key)
}

// KEK — срез KEK текущего мастера для самобэкапа. Соль и параметры KDF не
// секрет: они лишь привязывают вывод ключа к инстансу.
func (k *Keyring) KEK() (KEKSnapshot, error) {
	if k == nil {
		return KEKSnapshot{}, ErrLocked
	}
	k.kekMu.RLock()
	defer k.kekMu.RUnlock()
	if k.kek == nil {
		return KEKSnapshot{}, ErrLocked
	}
	return KEKSnapshot{
		Key:      append([]byte(nil), k.kek...),
		Salt:     append([]byte(nil), k.kekSalt...),
		Params:   k.kekParams,
		MasterFP: k.current,
	}, nil
}

// ChangePassphrase перезаворачивает все мастер-ключи под KEK новой фразы
// (v1.11).
//
// Не ротация мастера: Unlock разворачивает все мастер-ключи одной фразой, и
// новый ключ под новой фразой рядом со старыми под старой не дал бы инстансу
// подняться. Меняется только обёртка мастер-ключей; DEK'и, секреты и
// артефакты остаются как были.
//
// Текущая фраза обязательна: токена оператора мало, чтобы сменить то, чем
// открываются все копии. Всё одной транзакцией — половина ключей под новой
// фразой, половина под старой была бы тем же неподнимаемым инстансом.
func (k *Keyring) ChangePassphrase(ctx context.Context, current, next string, params KDFParams) error {
	if k == nil || len(k.masters) == 0 {
		return ErrLocked
	}
	if params == (KDFParams{}) {
		params = DefaultKDF
	}

	tx, err := k.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("начать транзакцию смены passphrase: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT fingerprint, wrapped_key, kdf_salt, kdf_params FROM S_MasterKeys`)
	if err != nil {
		return fmt.Errorf("прочитать мастер-ключи: %w", err)
	}
	type stored struct {
		fingerprint string
		wrapped     []byte
		salt        []byte
		params      KDFParams
	}
	var keys []stored
	for rows.Next() {
		var (
			s         stored
			rawParams string
		)
		if err := rows.Scan(&s.fingerprint, &s.wrapped, &s.salt, &rawParams); err != nil {
			_ = rows.Close()
			return fmt.Errorf("разобрать мастер-ключ: %w", err)
		}
		if err := json.Unmarshal([]byte(rawParams), &s.params); err != nil {
			_ = rows.Close()
			return fmt.Errorf("разобрать параметры KDF ключа %s: %w", s.fingerprint, err)
		}
		keys = append(keys, s)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("прочитать мастер-ключи: %w", err)
	}

	// Проверка текущей фразы — тем же способом, что Unlock: она верна, только
	// если разворачивает каждый ключ.
	for _, s := range keys {
		kek, err := deriveKEK(current, s.salt, s.params)
		if err != nil {
			return err
		}
		if _, err := unwrap(kek, s.wrapped); err != nil {
			return ErrWrongPassphrase
		}
	}

	rawParams, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("сериализовать параметры KDF: %w", err)
	}
	var currentKEK, currentSalt []byte
	for _, s := range keys {
		master, ok := k.masters[s.fingerprint]
		if !ok {
			return fmt.Errorf("мастер-ключ %s есть на диске, но не развёрнут", s.fingerprint)
		}
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return fmt.Errorf("сгенерировать соль: %w", err)
		}
		kek, err := deriveKEK(next, salt, params)
		if err != nil {
			return err
		}
		wrapped, err := wrap(kek, master)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE S_MasterKeys SET wrapped_key = ?, kdf_salt = ?, kdf_params = ? WHERE fingerprint = ?`,
			wrapped, salt, string(rawParams), s.fingerprint); err != nil {
			return fmt.Errorf("перезавернуть мастер-ключ %s: %w", s.fingerprint, err)
		}
		if s.fingerprint == k.current {
			currentKEK, currentSalt = kek, salt
		}
	}
	if currentKEK == nil {
		return errors.New("текущий мастер-ключ не найден на диске")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("зафиксировать смену passphrase: %w", err)
	}

	k.kekMu.Lock()
	k.kek, k.kekSalt, k.kekParams = currentKEK, currentSalt, params
	k.kekMu.Unlock()
	return nil
}

// OpenUnderPassphrase расшифровывает самобэкап при DR.
//
// KEK выводится из passphrase и соли (обе из спутника) — тем же способом, что
// при создании. Ничего из зашифрованного дампа для этого не нужно: круг
// разомкнут.
func OpenUnderPassphrase(r io.Reader, passphrase string, salt []byte, params KDFParams) (io.Reader, error) {
	kek, err := deriveKEK(passphrase, salt, params)
	if err != nil {
		return nil, err
	}
	return OpenReader(r, kek)
}

// NewDEK выдаёт ключ данных для новой точки: сырой — шифровать поток,
// завёрнутый — положить в регистр.
func (k *Keyring) NewDEK() (dek, wrapped []byte, err error) {
	if k == nil || len(k.masters) == 0 {
		return nil, nil, ErrLocked
	}
	dek = make([]byte, keySize)
	if _, err := rand.Read(dek); err != nil {
		return nil, nil, fmt.Errorf("сгенерировать DEK: %w", err)
	}
	wrapped, err = wrap(k.masters[k.current], dek)
	if err != nil {
		return nil, nil, err
	}
	return dek, wrapped, nil
}

// UnwrapDEK разворачивает ключ точки тем мастером, которым он был завёрнут.
func (k *Keyring) UnwrapDEK(wrapped []byte, fingerprint string) ([]byte, error) {
	if k == nil || len(k.masters) == 0 {
		return nil, ErrLocked
	}
	master, ok := k.masters[fingerprint]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownMaster, fingerprint)
	}
	dek, err := unwrap(master, wrapped)
	if err != nil {
		return nil, fmt.Errorf("развернуть DEK точки: %w", err)
	}
	return dek, nil
}

// SavePointKey кладёт завёрнутый DEK в регистр КлючиТочек.
// В артефакт и meta.yml он не попадает никогда (инв. 4, 27).
func (k *Keyring) SavePointKey(ctx context.Context, pointID string, wrapped []byte) error {
	return k.SavePointKeyWith(ctx, k.db, pointID, wrapped)
}

// Execer — через что писать: сама база или транзакция вызывающего.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// SavePointKeyWith — то же, но в транзакции вызывающего. Ключ ссылается на
// точку внешним ключом, и задача кладёт точку и её DEK одним шагом: точки без
// ключа (нерасшифровываемой) и ключа без точки быть не должно.
func (k *Keyring) SavePointKeyWith(ctx context.Context, exec Execer, pointID string, wrapped []byte) error {
	_, err := exec.ExecContext(ctx,
		`INSERT INTO S_PointKeys (point_id, wrapped_dek, master_key_fingerprint)
		 VALUES (?,?,?)
		 ON CONFLICT(point_id) DO UPDATE SET
		     wrapped_dek = excluded.wrapped_dek,
		     master_key_fingerprint = excluded.master_key_fingerprint`,
		pointID, wrapped, k.current)
	if err != nil {
		return fmt.Errorf("сохранить ключ точки %s: %w", pointID, err)
	}
	return nil
}

// PointDEK достаёт и разворачивает ключ точки.
func (k *Keyring) PointDEK(ctx context.Context, pointID string) ([]byte, error) {
	var (
		wrapped     []byte
		fingerprint string
	)
	err := k.db.QueryRowContext(ctx,
		`SELECT wrapped_dek, master_key_fingerprint FROM S_PointKeys WHERE point_id = ?`,
		pointID).Scan(&wrapped, &fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("ключ точки %s не найден: расшифровать артефакт нечем", pointID)
	}
	if err != nil {
		return nil, fmt.Errorf("прочитать ключ точки %s: %w", pointID, err)
	}
	return k.UnwrapDEK(wrapped, fingerprint)
}

// RotateMaster создаёт новый мастер-ключ и перезаворачивает им все DEK'и.
//
// Терабайты при этом не перешифровываются: артефакты неприкосновенны — в том
// числе физически, на WORM-назначении. Меняется только содержимое регистра
// ключей, и ровно ради этого DEK'и вынесены из артефактов (инв. 27).
//
// Старые мастер-ключи остаются в таблице: если re-wrap оборвётся, часть DEK'ов
// останется завёрнутой ими, и без них эти точки не открыть.
func (k *Keyring) RotateMaster(ctx context.Context, passphrase string, params KDFParams) (string, error) {
	if k == nil || len(k.masters) == 0 {
		return "", ErrLocked
	}

	master := make([]byte, keySize)
	if _, err := rand.Read(master); err != nil {
		return "", fmt.Errorf("сгенерировать мастер-ключ: %w", err)
	}
	fingerprint, kek, salt, used, err := storeMaster(ctx, k.db, master, passphrase, params)
	if err != nil {
		return "", err
	}
	k.masters[fingerprint] = master
	previous := k.current
	k.current = fingerprint
	// Самобэкап шифруется под KEK текущего мастера — после ротации это новый KEK.
	k.kekMu.Lock()
	k.kek, k.kekSalt, k.kekParams = kek, salt, used
	k.kekMu.Unlock()

	// Текущим уже стал новый ключ, и это правильно: новые точки и секреты
	// должны заворачиваться им. Недоперезавёрнутое остаётся на прежнем мастере —
	// он никуда не делся, следующий проход доберёт.
	if err := k.rewrapPointKeys(ctx); err != nil {
		return fingerprint, fmt.Errorf("перезавернуть ключи точек (прежний мастер %s сохранён): %w", previous, err)
	}
	if err := k.RewrapSecrets(ctx); err != nil {
		return fingerprint, fmt.Errorf("перезавернуть секреты (прежний мастер %s сохранён): %w", previous, err)
	}
	return fingerprint, nil
}

func (k *Keyring) rewrapPointKeys(ctx context.Context) error {
	rows, err := k.db.QueryContext(ctx,
		`SELECT point_id, wrapped_dek, master_key_fingerprint FROM S_PointKeys
		  WHERE master_key_fingerprint <> ?`, k.current)
	if err != nil {
		return fmt.Errorf("выбрать ключи точек: %w", err)
	}

	type entry struct {
		pointID     string
		wrapped     []byte
		fingerprint string
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.pointID, &e.wrapped, &e.fingerprint); err != nil {
			rows.Close()
			return fmt.Errorf("разобрать ключ точки: %w", err)
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("выбрать ключи точек: %w", err)
	}

	for _, e := range entries {
		dek, err := k.UnwrapDEK(e.wrapped, e.fingerprint)
		if err != nil {
			return err
		}
		rewrapped, err := wrap(k.masters[k.current], dek)
		if err != nil {
			return err
		}
		if _, err := k.db.ExecContext(ctx,
			`UPDATE S_PointKeys
			    SET wrapped_dek = ?, master_key_fingerprint = ?, rewrapped_at = CURRENT_TIMESTAMP
			  WHERE point_id = ?`, rewrapped, k.current, e.pointID); err != nil {
			return fmt.Errorf("обновить ключ точки %s: %w", e.pointID, err)
		}
	}
	return nil
}

func storeMaster(
	ctx context.Context, db *sql.DB, master []byte, passphrase string, params KDFParams,
) (fingerprint string, kek, salt []byte, used KDFParams, err error) {
	if params == (KDFParams{}) {
		params = DefaultKDF
	}
	salt = make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", nil, nil, params, fmt.Errorf("сгенерировать соль: %w", err)
	}
	kek, err = deriveKEK(passphrase, salt, params)
	if err != nil {
		return "", nil, nil, params, err
	}
	wrapped, err := wrap(kek, master)
	if err != nil {
		return "", nil, nil, params, err
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		return "", nil, nil, params, fmt.Errorf("сериализовать параметры KDF: %w", err)
	}

	fingerprint = Fingerprint(master)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, nil, params, fmt.Errorf("начать транзакцию мастер-ключа: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `UPDATE S_MasterKeys SET is_current = 0`); err != nil {
		return "", nil, nil, params, fmt.Errorf("снять признак текущего с прежних ключей: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO S_MasterKeys (fingerprint, wrapped_key, kdf_salt, kdf_params, is_current)
		 VALUES (?,?,?,?,1)`, fingerprint, wrapped, salt, string(rawParams)); err != nil {
		return "", nil, nil, params, fmt.Errorf("сохранить мастер-ключ: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", nil, nil, params, fmt.Errorf("зафиксировать мастер-ключ: %w", err)
	}
	return fingerprint, kek, salt, params, nil
}

// Fingerprint — отпечаток ключа. Хеш, а не сам ключ: он попадает в регистр
// и в логи ротации.
func Fingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:8])
}

func deriveKEK(passphrase string, salt []byte, params KDFParams) ([]byte, error) {
	if params == (KDFParams{}) {
		params = DefaultKDF
	}
	kek, err := scrypt.Key([]byte(passphrase), salt, params.N, params.R, params.P, keySize)
	if err != nil {
		return nil, fmt.Errorf("вывести KEK из passphrase: %w", err)
	}
	return kek, nil
}

// wrap/unwrap — AES-GCM с nonce в начале. Оборачиваются только ключи:
// это короткие значения, поток шифруется чанками (см. stream.go).
func wrap(key, plaintext []byte) ([]byte, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("сгенерировать nonce: %w", err)
	}
	return aead.Seal(nonce, nonce, plaintext, nil), nil
}

func unwrap(key, sealed []byte) ([]byte, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize() {
		return nil, errors.New("завёрнутое значение короче nonce")
	}
	nonce, body := sealed[:aead.NonceSize()], sealed[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, body, nil)
	if err != nil {
		return nil, errors.New("развернуть не удалось: не тот ключ или значение повреждено")
	}
	return plain, nil
}
