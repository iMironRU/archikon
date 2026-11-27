//go:build !windows

package crypto

import "errors"

// ErrDPAPINotAvailable — платформа без DPAPI: на Linux и macOS авторазблокировку
// делает менеджер служб (systemd-credential, launchd), и подменять его своим
// хранилищем фразы мы не будем.
var ErrDPAPINotAvailable = errors.New("авторазблокировка через DPAPI доступна только в Windows")

func SealForMachine([]byte) ([]byte, error)      { return nil, ErrDPAPINotAvailable }
func OpenForMachine([]byte) ([]byte, error)      { return nil, ErrDPAPINotAvailable }
