//go:build !windows

package vss

import (
	"context"
	"fmt"
)

// Вне Windows теневого копирования нет. Снимки LVM/ZFS/btrfs — отдельная
// реализация `fs_snapshot` (мастер §8.1), а не ветка этой.
type unsupportedSnapshotter struct{}

func platformSnapshotter(string) Snapshotter { return unsupportedSnapshotter{} }

func (unsupportedSnapshotter) Check() error {
	return fmt.Errorf("%w: VSS есть только в Windows", ErrSnapshotsUnavailable)
}

func (u unsupportedSnapshotter) Snapshot(context.Context, string) (Snapshot, error) {
	return nil, u.Check()
}

// SweepOrphanSnapshots: снимков здесь не снимают — и сирот быть не может.
func SweepOrphanSnapshots(string) ([]string, error) { return nil, nil }
