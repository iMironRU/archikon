//go:build !windows

package main

import (
	"context"
	"errors"
)

// Вне Windows служб диспетчера нет: демон запускается из консоли или
// системным менеджером (systemd и т. п.) как обычный процесс.
func isWindowsService() bool { return false }

func runService(func(ctx context.Context) error) error {
	return errors.New("служба Windows доступна только на Windows")
}
