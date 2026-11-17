package crypto

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Области секретов. Разделяем не ради порядка, а чтобы креды бэкапа на СУБД
// нельзя было случайно достать по идентификатору назначения.
const (
	ScopeDestination = "DESTINATION"
	ScopeDBBackup    = "DB_BACKUP_USER"
	ScopeChannel     = "CHANNEL"
	ScopeRas         = "RAS"
)

// ErrSecretNotFound — секрета нет. Для назначения это штатная ситуация
// (локальная папка кредов не требует), для SFTP — повод отказать в задаче.
var ErrSecretNotFound = errors.New("секрет не найден")

// SaveSecret кладёт значение под мастер-ключом.
//
// Секреты не попадают ни в журнал намерений, ни в git-экспорт, ни в самобэкап
// в открытом виде — и именно поэтому DR начинается с ручного ввода кредов
// назначения (§6.2): круг «креды внутри самобэкапа» иначе не разорвать.
func (k *Keyring) SaveSecret(ctx context.Context, scope, ownerRef string, value []byte) error {
	if k == nil || len(k.masters) == 0 {
		return ErrLocked
	}
	sealed, err := wrap(k.masters[k.current], value)
	if err != nil {
		return fmt.Errorf("зашифровать секрет %s/%s: %w", scope, ownerRef, err)
	}

	_, err = k.db.ExecContext(ctx,
		`INSERT INTO S_Secrets (id, scope, owner_ref, encrypted_value, master_key_fingerprint)
		 VALUES (?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET
		     encrypted_value = excluded.encrypted_value,
		     master_key_fingerprint = excluded.master_key_fingerprint,
		     updated_at = CURRENT_TIMESTAMP`,
		secretID(scope, ownerRef), scope, ownerRef, sealed, k.current)
	if err != nil {
		return fmt.Errorf("сохранить секрет %s/%s: %w", scope, ownerRef, err)
	}
	return nil
}

// Secret возвращает расшифрованное значение.
func (k *Keyring) Secret(ctx context.Context, scope, ownerRef string) ([]byte, error) {
	if k == nil || len(k.masters) == 0 {
		return nil, ErrLocked
	}

	var (
		sealed      []byte
		fingerprint string
	)
	err := k.db.QueryRowContext(ctx,
		`SELECT encrypted_value, master_key_fingerprint FROM S_Secrets WHERE id = ?`,
		secretID(scope, ownerRef)).Scan(&sealed, &fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s/%s", ErrSecretNotFound, scope, ownerRef)
	}
	if err != nil {
		return nil, fmt.Errorf("прочитать секрет %s/%s: %w", scope, ownerRef, err)
	}

	master, ok := k.masters[fingerprint]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownMaster, fingerprint)
	}
	value, err := unwrap(master, sealed)
	if err != nil {
		return nil, fmt.Errorf("развернуть секрет %s/%s: %w", scope, ownerRef, err)
	}
	return value, nil
}

// DeleteSecret убирает значение — например, когда назначение снято.
func (k *Keyring) DeleteSecret(ctx context.Context, scope, ownerRef string) error {
	if _, err := k.db.ExecContext(ctx,
		`DELETE FROM S_Secrets WHERE id = ?`, secretID(scope, ownerRef)); err != nil {
		return fmt.Errorf("удалить секрет %s/%s: %w", scope, ownerRef, err)
	}
	return nil
}

// RewrapSecrets перезаворачивает секреты текущим мастер-ключом.
// Зовётся после ротации: иначе секреты остались бы на старом ключе и держали
// бы его живым дольше нужного.
func (k *Keyring) RewrapSecrets(ctx context.Context) error {
	if k == nil || len(k.masters) == 0 {
		return ErrLocked
	}

	rows, err := k.db.QueryContext(ctx,
		`SELECT id, encrypted_value, master_key_fingerprint FROM S_Secrets
		  WHERE master_key_fingerprint <> ?`, k.current)
	if err != nil {
		return fmt.Errorf("выбрать секреты: %w", err)
	}

	type entry struct {
		id          string
		sealed      []byte
		fingerprint string
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.sealed, &e.fingerprint); err != nil {
			rows.Close()
			return fmt.Errorf("разобрать секрет: %w", err)
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("выбрать секреты: %w", err)
	}

	for _, e := range entries {
		master, ok := k.masters[e.fingerprint]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUnknownMaster, e.fingerprint)
		}
		value, err := unwrap(master, e.sealed)
		if err != nil {
			return fmt.Errorf("развернуть секрет %s: %w", e.id, err)
		}
		rewrapped, err := wrap(k.masters[k.current], value)
		if err != nil {
			return err
		}
		if _, err := k.db.ExecContext(ctx,
			`UPDATE S_Secrets SET encrypted_value = ?, master_key_fingerprint = ?,
			                      updated_at = CURRENT_TIMESTAMP
			  WHERE id = ?`, rewrapped, k.current, e.id); err != nil {
			return fmt.Errorf("обновить секрет %s: %w", e.id, err)
		}
	}
	return nil
}

// secretID — детерминированный ключ: у владельца одна запись на область,
// и повторное сохранение обновляет её, а не плодит вторую.
func secretID(scope, ownerRef string) string {
	return scope + ":" + ownerRef
}
