// Package api — локальный HTTP-интерфейс инстанса.
//
// Основание: archikon.md §13, design-doc §3.
//
// API — источник контракта, PWA лишь его клиент (инв. 25). Инстансы
// независимы, кросс-инстансной авторизации нет (инв. 30): всё, что здесь есть,
// работает с одним локальным состоянием.
package api

import (
	"context"
	"database/sql"
	"errors"
	"sync"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/pkg/sdk"
)

// Режимы инстанса (§12.2 мастера).
//
// LOCKED и RECOVERY не одно и то же: первый говорит «расшифруй меня»,
// второй — «восстанови меня с нуля». Их нельзя показывать одним экраном,
// потому и различаются здесь, а не в UI.
const (
	ModeNormal   = "NORMAL"
	ModeLocked   = "LOCKED"
	ModeRecovery = "RECOVERY"
)

// ErrLocked — операция требует развёрнутых ключей.
var ErrLocked = errors.New("инстанс заблокирован")

// Instance — режим и ключи. Единственное изменяемое состояние процесса.
type Instance struct {
	db *sql.DB

	mu      sync.RWMutex
	mode    string
	keyring *crypto.Keyring

	// unlocked закрывается, когда ключи развёрнуты: демон, стартовавший в
	// LOCKED, ждёт его, чтобы начать работу (v1.11).
	unlocked     chan struct{}
	unlockedOnce sync.Once

	// restart закрывается, когда состояние восстановлено из самобэкапа: демон
	// перезапускает себя сам и подхватывает его (v1.17).
	restart     chan struct{}
	restartOnce sync.Once

	// recovery — назначение, введённое при DR-bootstrap. Держим между
	// вызовами: bootstrap ввёл creds и увидел список, restore выбирает архив.
	recovery *recoverySession
	// RestoredPath — куда recovery складывает расшифрованное состояние.
	// Демон подхватывает файл при следующем старте; горячая подмена открытого
	// файла состояния ненадёжна (на Windows невозможна), поэтому не делаем её.
	RestoredPath string
}

type recoverySession struct {
	storage sdk.StoragePlugin
	creds   []byte
}

// NewInstance определяет режим по тому, что лежит на диске.
//
// Чистый инстанс — это RECOVERY: намерения нет, ключей нет, и предлагать ему
// ввести passphrase бессмысленно — расшифровывать нечего.
func NewInstance(ctx context.Context, db *sql.DB) (*Instance, error) {
	inst := &Instance{db: db, mode: ModeRecovery, unlocked: make(chan struct{}), restart: make(chan struct{})}

	var masters int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM S_MasterKeys`).Scan(&masters); err != nil {
		return nil, err
	}
	if masters > 0 {
		inst.mode = ModeLocked
	}
	return inst, nil
}

// Mode — текущий режим.
func (i *Instance) Mode() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.mode
}

// Unlock разворачивает ключи: LOCKED → NORMAL.
func (i *Instance) Unlock(ctx context.Context, passphrase string) error {
	keyring, err := crypto.Unlock(ctx, i.db, passphrase)
	if err != nil {
		return err
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	i.keyring = keyring
	i.mode = ModeNormal
	i.markUnlocked()
	return nil
}

// Initialize заводит ключи чистого инстанса: RECOVERY → NORMAL (v1.17).
// crypto.Initialize сам откажет, если мастер-ключ уже есть.
func (i *Instance) Initialize(ctx context.Context, passphrase string, params crypto.KDFParams) error {
	if params == (crypto.KDFParams{}) {
		params = crypto.DefaultKDF
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.mode != ModeRecovery {
		return ErrNotClean
	}
	keyring, err := crypto.Initialize(ctx, i.db, passphrase, params)
	if err != nil {
		return err
	}
	i.keyring = keyring
	i.mode = ModeNormal
	i.markUnlocked()
	return nil
}

// ErrNotClean — инстанс уже заведён: новый экземпляр поверх не создаётся.
var ErrNotClean = errors.New("инстанс уже заведён: новый экземпляр создаётся только на чистом")

// Adopt принимает уже развёрнутую связку ключей — так демон, поднявший ключи
// при старте, отдаёт их API, не заставляя вводить passphrase дважды.
func (i *Instance) Adopt(keyring *crypto.Keyring) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.keyring = keyring
	i.mode = ModeNormal
	i.markUnlocked()
}

// RequestRestart — состояние восстановлено, демону пора перезапуститься (v1.17).
func (i *Instance) RequestRestart() { i.restartOnce.Do(func() { close(i.restart) }) }

// RestartRequested закрывается по RequestRestart.
func (i *Instance) RestartRequested() <-chan struct{} { return i.restart }

// Unlocked закрывается, когда ключи развёрнуты.
func (i *Instance) Unlocked() <-chan struct{} { return i.unlocked }

func (i *Instance) markUnlocked() {
	i.unlockedOnce.Do(func() { close(i.unlocked) })
}

// Keyring отдаёт ключи или отказывает, если инстанс не разблокирован.
func (i *Instance) Keyring() (*crypto.Keyring, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.keyring == nil {
		return nil, ErrLocked
	}
	return i.keyring, nil
}

// SetRecovery сохраняет назначение DR-bootstrap для следующего шага.
func (i *Instance) SetRecovery(storage sdk.StoragePlugin, creds []byte) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.recovery = &recoverySession{storage: storage, creds: creds}
}

// Recovery отдаёт назначение, введённое при bootstrap.
func (i *Instance) Recovery() (sdk.StoragePlugin, []byte, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.recovery == nil {
		return nil, nil, false
	}
	return i.recovery.storage, i.recovery.creds, true
}
