package crypto

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// AutoUnlockFile — файл с запечатанной фразой. Лежит рядом с базой: доступ к
// каталогу состояния и так только у SYSTEM и администраторов.
const AutoUnlockFile = "autounlock.sealed"

// SaveSealedPassphrase запечатывает фразу ключом машины и кладёт в каталог
// состояния. Тест на возможность проверяем сразу: если DPAPI недоступен,
// оператор узнает об этом при включении, а не при следующем ребуте.
func SaveSealedPassphrase(dir, passphrase string) error {
	if passphrase == "" {
		return errors.New("пустая фраза")
	}
	sealed, err := SealForMachine([]byte(passphrase))
	if err != nil {
		return err
	}
	path := filepath.Join(dir, AutoUnlockFile)
	// 0600: запечатанный файл бесполезен без DPAPI, но и читать его чужим
	// нечего. На Windows права даёт ACL каталога состояния.
	if err := os.WriteFile(path, sealed, 0o600); err != nil {
		return fmt.Errorf("записать %s: %w", path, err)
	}
	return nil
}

// LoadSealedPassphrase достаёт фразу для авторазблокировки.
//
// Отсутствие файла — не ошибка: это обычное состояние «авторазблокировка
// выключена». А вот испорченный или чужой файл — ошибка, и её надо сказать
// вслух: молча вставший в LOCKED сервер резервного копирования хуже, чем
// внятное сообщение.
func LoadSealedPassphrase(dir string) (string, error) {
	path := filepath.Join(dir, AutoUnlockFile)
	sealed, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("прочитать %s: %w", path, err)
	}
	plain, err := OpenForMachine(sealed)
	if err != nil {
		return "", fmt.Errorf("распечатать фразу из %s: %w", path, err)
	}
	return string(plain), nil
}

// RemoveSealedPassphrase — выключение авторазблокировки.
func RemoveSealedPassphrase(dir string) error {
	err := os.Remove(filepath.Join(dir, AutoUnlockFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
