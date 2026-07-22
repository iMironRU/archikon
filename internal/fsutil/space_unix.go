//go:build !windows

// Package fsutil — тонкие обёртки над файловой системой, нужные и ядру, и
// плагинам: место на томе спрашивает и pre-flight, и check_quota.
package fsutil

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// Free — свободное и общее место файловой системы каталога.
// Bavail, а не Bfree: резерв суперпользователя нам недоступен, и обещать
// его в pre-flight нельзя.
func Free(dir string) (free, total int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, fmt.Errorf("узнать место на %s: %w", dir, err)
	}
	bsize := int64(st.Bsize)
	return int64(st.Bavail) * bsize, int64(st.Blocks) * bsize, nil
}
