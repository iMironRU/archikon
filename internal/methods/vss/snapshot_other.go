//go:build !windows && !linux

package vss

import (
	"context"
	"fmt"
)

// Ни Windows (VSS), ни Linux (ZFS или копия каталога) — значит снимков нет.
// Здесь остаются macOS и прочие: там файловые базы пока не поддерживаются,
// и честнее отказать на pre-flight, чем сделать вид, что копия снята.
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
