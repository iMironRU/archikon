//go:build windows

// Package fsutil — тонкие обёртки над файловой системой, нужные и ядру, и
// плагинам: место на томе спрашивает и pre-flight, и check_quota.
package fsutil

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// Free — свободное и общее место тома, на котором лежит каталог.
// Берём доступное вызывающему пользователю (с учётом квот), а не «свободное
// на томе»: под квотой второе врёт в большую сторону.
func Free(dir string) (free, total int64, err error) {
	pathPtr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("путь %s: %w", dir, err)
	}
	var freeForCaller, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(pathPtr, &freeForCaller, &totalBytes, &totalFree); err != nil {
		return 0, 0, fmt.Errorf("узнать место на %s: %w", dir, err)
	}
	return int64(freeForCaller), int64(totalBytes), nil
}
