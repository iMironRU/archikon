//go:build linux

package vss

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Снимок файловой базы на Linux (v1.50).
//
// На Windows снимок тома делает VSS. Здесь два пути, и выбор честный:
//
//  1. ZFS — настоящий снимок: мгновенный, без копирования данных, читаем прямо
//     из `.zfs/snapshot/<имя>/`. Это то, что нужно на файловом сервере с базами
//     на десятки гигабайт.
//  2. Копия каталога во временный staging — если ZFS нет. Тогда снимок нельзя
//     назвать согласованным: файл 1CD копируется, пока 1С в него пишет. Продукт
//     это уже умеет и говорит прямо (`snapshot_mode=crash-consistent`, флаг
//     «без паузы записи» в карточке точки и предупреждение до восстановления),
//     поэтому подмена смысла не происходит — меняется только цена: копия идёт
//     дважды и временно занимает место.
//
// LVM thin — следующий шаг, отдельной реализацией: логика выбора тома и работа
// с dmsetup слишком отличаются, чтобы лепить их в этот файл.

type linuxSnapshotter struct {
	stateDir string
}

func platformSnapshotter(stateDir string) Snapshotter { return &linuxSnapshotter{stateDir: stateDir} }

// Check: путь есть всегда — либо ZFS, либо копия. Отказывать не из-за чего;
// какой путь выбран, видно в журнале задачи и в meta.yml.
func (l *linuxSnapshotter) Check() error { return nil }

func (l *linuxSnapshotter) Snapshot(ctx context.Context, dir string) (Snapshot, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if ds, mount, ok := zfsDatasetFor(ctx, dir); ok {
		if snap, err := takeZFSSnapshot(ctx, ds, mount, dir); err == nil {
			return snap, nil
		}
		// ZFS нашёлся, но снимок не снялся (нет прав, пул занят) — не падаем:
		// копия тоже рабочий путь, а причина уйдёт в журнал через ошибку задачи.
	}
	return copyDirectorySnapshot(ctx, l.stateDir, dir)
}

// ── ZFS ────────────────────────────────────────────────────────────────────

type zfsSnapshot struct {
	dataset string
	name    string
	dir     string
}

func (z *zfsSnapshot) Path() string { return z.dir }
func (z *zfsSnapshot) Release() error {
	// Уничтожение снимка не должно ронять задачу: копия уже снята, а не
	// освободившийся позже снимок подчистит SweepOrphanSnapshots.
	cmd := exec.Command("zfs", "destroy", z.dataset+"@"+z.name)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Run()
}

// zfsDatasetFor ищет набор данных, на котором лежит каталог: берём самый длинный
// подходящий mountpoint, иначе для базы в /tank/1c/Base найдётся /tank.
func zfsDatasetFor(ctx context.Context, dir string) (dataset, mount string, ok bool) {
	out, err := exec.CommandContext(ctx, "zfs", "list", "-H", "-o", "name,mountpoint").Output()
	if err != nil {
		return "", "", false
	}
	cleaned := filepath.Clean(dir)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] == "none" || fields[1] == "legacy" {
			continue
		}
		name, mp := fields[0], filepath.Clean(fields[1])
		if !strings.HasPrefix(cleaned+"/", mp+"/") {
			continue
		}
		if len(mp) >= len(mount) {
			dataset, mount, ok = name, mp, true
		}
	}
	return dataset, mount, ok
}

func takeZFSSnapshot(ctx context.Context, dataset, mount, dir string) (Snapshot, error) {
	name := "archikon-" + strconv.FormatInt(time.Now().Unix(), 10)
	cmd := exec.CommandContext(ctx, "zfs", "snapshot", dataset+"@"+name)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("zfs snapshot %s@%s: %v (%s)", dataset, name, err, strings.TrimSpace(string(out)))
	}
	rel, err := filepath.Rel(mount, filepath.Clean(dir))
	if err != nil || strings.HasPrefix(rel, "..") {
		_ = (&zfsSnapshot{dataset: dataset, name: name}).Release()
		return nil, fmt.Errorf("%s не внутри %s", dir, mount)
	}
	inside := filepath.Join(mount, ".zfs", "snapshot", name, rel)
	if st, err := os.Stat(inside); err != nil || !st.IsDir() {
		// snapdir=hidden: .zfs/snapshot есть, но без прав доступа каталог не
		// читается. Честнее сказать это, чем лить пустую копию.
		_ = (&zfsSnapshot{dataset: dataset, name: name}).Release()
		return nil, fmt.Errorf("в снимке нет каталога %s (проверьте snapdir и права)", inside)
	}
	return &zfsSnapshot{dataset: dataset, name: name, dir: inside}, nil
}

// ── Копия каталога ─────────────────────────────────────────────────────────

type copiedSnapshot struct {
	dir     string
	cleanup func() error
}

func (c *copiedSnapshot) Path() string { return c.dir }
func (c *copiedSnapshot) Release() error {
	if c.cleanup == nil {
		return nil
	}
	return c.cleanup()
}

// copyDirectorySnapshot копирует базу во временный каталог рядом с состоянием.
// Место освобождается в Release; брошенное убирает SweepStagingDir на старте.
func copyDirectorySnapshot(ctx context.Context, stateDir, dir string) (Snapshot, error) {
	base := filepath.Join(stateDir, "staging")
	if err := os.MkdirAll(base, 0o750); err != nil {
		return nil, fmt.Errorf("создать staging: %w", err)
	}
	tmp, err := os.MkdirTemp(base, "snapshot-")
	if err != nil {
		return nil, fmt.Errorf("временный каталог снимка: %w", err)
	}
	cleanup := func() error { return os.RemoveAll(tmp) }

	err = filepath.WalkDir(dir, func(full string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(tmp, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		return copyFile(full, target)
	})
	if err != nil {
		_ = cleanup()
		return nil, fmt.Errorf("скопировать %s для снимка: %w", dir, err)
	}
	return &copiedSnapshot{dir: tmp, cleanup: cleanup}, nil
}

func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
		return err
	}
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}

// SweepOrphanSnapshots убирает снимки, брошенные падением демона: и zfs-снимки
// с нашим префиксом, и остатки staging.
func SweepOrphanSnapshots(stateDir string) ([]string, error) {
	var removed []string
	matches, _ := filepath.Glob(filepath.Join(stateDir, "staging", "snapshot-*"))
	for _, m := range matches {
		if err := os.RemoveAll(m); err == nil {
			removed = append(removed, m)
		}
	}
	out, err := exec.Command("zfs", "list", "-H", "-t", "snapshot", "-o", "name").Output()
	if err != nil {
		return removed, nil
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, name := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		at := strings.LastIndex(name, "@archikon-")
		if at < 0 {
			continue
		}
		ts, convErr := strconv.ParseInt(name[at+len("@archikon-"):], 10, 64)
		if convErr != nil || time.Unix(ts, 0).After(cutoff) {
			continue
		}
		if err := exec.Command("zfs", "destroy", name).Run(); err == nil {
			removed = append(removed, name)
		}
	}
	return removed, nil
}

// ErrSnapshotsUnavailable остаётся для совместимости: на Linux она больше не
// возвращается, потому что путь «копия каталога» доступен всегда.
var _ = errors.Is
