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
}

// NewInstance определяет режим по тому, что лежит на диске.
//
// Чистый инстанс — это RECOVERY: намерения нет, ключей нет, и предлагать ему
// ввести passphrase бессмысленно — расшифровывать нечего.
func NewInstance(ctx context.Context, db *sql.DB) (*Instance, error) {
	inst := &Instance{db: db, mode: ModeRecovery}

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
	return nil
}

// Adopt принимает уже развёрнутую связку ключей — так демон, поднявший ключи
// при старте, отдаёт их API, не заставляя вводить passphrase дважды.
func (i *Instance) Adopt(keyring *crypto.Keyring) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.keyring = keyring
	i.mode = ModeNormal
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
