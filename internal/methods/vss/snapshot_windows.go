//go:build windows

package vss

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	govss "github.com/mxk/go-vss"
	"golang.org/x/sys/windows"
)

// wmiSnapshotter снимает теневые копии через WMI (Win32_ShadowCopy, контекст
// ClientAccessible) — библиотекой go-vss, чистым Go без cgo.
//
// Контекст без писателей VSS — не уступка: писателя у 1С нет (в платформе нет
// ни одной ссылки на vssapi), и снимок файловой базы crash-consistent при
// любом контексте (design-doc §0.1, v1.2). Зато снимок постоянный — отсюда
// журнал выданных снимков и уборка сирот на старте (journal.go).
//
// TODO(открытый вопрос, мастер §15): «транзакционно тихий» снимок — короткая
// блокировка .1CL на время создания снимка, как делают утилиты сообщества.
// Механизм в документации 1С не описан и в 8.3.27 (файлы .cfl) мог
// измениться; без эмпирики не делаем.
type wmiSnapshotter struct {
	journal *journal
}

func platformSnapshotter(stateDir string) Snapshotter {
	return &wmiSnapshotter{journal: openJournal(stateDir)}
}

// Check: снимки тома требуют повышенного процесса — администратора или
// LocalSystem (так работает служба).
func (s *wmiSnapshotter) Check() error {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return fmt.Errorf("%w: процесс без прав администратора — Архикон должен работать службой (LocalSystem) или из повышенной консоли",
			ErrSnapshotsUnavailable)
	}
	return nil
}

// Повтор при «другая операция теневого копирования уже идёт» (код 9): VSS
// занят чужим снимком — точкой восстановления Windows, другим бэкапом.
const (
	busyRetries = 3
	busyPause   = 10 * time.Second
)

func (s *wmiSnapshotter) Snapshot(ctx context.Context, dir string) (Snapshot, error) {
	if err := s.Check(); err != nil {
		return nil, err
	}
	volume, rel, err := govss.SplitVolume(dir)
	if err != nil {
		return nil, fmt.Errorf("определить том каталога %s: %w", dir, err)
	}

	id, err := createWithRetry(ctx, volume)
	if err != nil {
		return nil, fmt.Errorf("снять снимок тома %s: %w", volume, err)
	}
	// Сначала — в журнал. Не записался — снимок не отслеживаем, значит и не
	// оставляем: удаляем сразу.
	if err := s.journal.add(id, volume); err != nil {
		_ = govss.Remove(id)
		return nil, err
	}

	snap := &wmiSnapshot{id: id, journal: s.journal}
	copyInfo, err := govss.Get(id)
	if err != nil {
		_ = snap.Release()
		return nil, fmt.Errorf("прочитать снимок %s: %w", id, err)
	}

	// Путь собираем конкатенацией, без filepath.Join/Clean: корень устройства
	// снимка без хвостового «\» не открывается, а Clean этот «\» отрезает
	// (golang/go#67880).
	snap.path = copyInfo.DeviceObject + `\`
	if rel != "." && rel != "" {
		snap.path += strings.TrimPrefix(filepath.FromSlash(rel), `\`)
	}
	return snap, nil
}

func createWithRetry(ctx context.Context, volume string) (string, error) {
	for attempt := 1; ; attempt++ {
		id, err := govss.Create(volume)
		var code govss.CreateError
		if err == nil || !errors.As(err, &code) || code != 9 || attempt >= busyRetries {
			return id, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(busyPause):
		}
	}
}

type wmiSnapshot struct {
	id      string
	path    string
	journal *journal

	mu       sync.Mutex
	released bool
}

func (s *wmiSnapshot) Path() string { return s.path }

// Release удаляет снимок и вычёркивает его из журнала. Не удалился — запись
// в журнале остаётся: снимок уберёт Cleanup или уборка на старте.
func (s *wmiSnapshot) Release() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		return nil
	}
	if err := removeSnapshot(s.id); err != nil {
		return err
	}
	if err := s.journal.remove(s.id); err != nil {
		return err
	}
	s.released = true
	return nil
}

// removeSnapshot удаляет снимок. go-vss не отличает «такого снимка нет» от
// прочих отказов WMI — переспрашиваем список: снимка нет, значит цель
// достигнута (его могли удалить руками или вместе с томом).
func removeSnapshot(id string) error {
	err := govss.Remove(id)
	if err == nil {
		return nil
	}
	if exists, listErr := snapshotExists(id); listErr == nil && !exists {
		return nil
	}
	return fmt.Errorf("удалить снимок %s: %w", id, err)
}

func snapshotExists(id string) (bool, error) {
	all, err := govss.List("")
	if err != nil {
		return false, err
	}
	want := strings.Trim(id, "{}")
	for _, sc := range all {
		if strings.EqualFold(strings.Trim(sc.ID, "{}"), want) {
			return true, nil
		}
	}
	return false, nil
}

// SweepOrphanSnapshots удаляет снимки, оставленные прерванными задачами.
// Зовётся на старте демона, до планировщика: в этот момент ни одна задача не
// идёт, и всё, что в журнале, — сироты (инв. 23).
func SweepOrphanSnapshots(stateDir string) ([]string, error) {
	j := openJournal(stateDir)
	if j == nil {
		return nil, nil
	}
	return j.sweep(removeSnapshot)
}
