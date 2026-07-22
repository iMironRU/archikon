//go:build !windows

package local

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// diskUsage — свободное и общее место файловой системы каталога.
// Bavail, а не Bfree: резерв суперпользователя нам недоступен, и обещать
// его в pre-flight нельзя.
func diskUsage(dir string) (free, total int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, fmt.Errorf("узнать место на %s: %w", dir, err)
	}
	bsize := int64(st.Bsize)
	return int64(st.Bavail) * bsize, int64(st.Blocks) * bsize, nil
}
