package vss

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Журнал выданных снимков тома.
//
// Снимок, который снимает Windows-реализация, постоянный: он переживает и
// падение процесса, и перезагрузку, держит место на томе и съедает лимит
// снимков (64 на том по умолчанию). Убитый посреди копии демон оставил бы его
// навсегда — а инв. 23 требует уборки и на аварийном пути.
//
// Поэтому снимок записывается в журнал сразу после создания, до любой работы
// с ним, и вычёркивается после удаления. Что осталось в журнале к старту
// демона — сироты прерванных задач; их удаляет SweepOrphanSnapshots.
//
// Чужие снимки (System Restore, «Предыдущие версии», другой софт) журнал не
// знает и не трогает: удалять разрешено только своё.

const journalFile = "vss-snapshots.journal"

// journalMu — журнал один на каталог состояния, а пишут его стратегии,
// которых ядро создаёт по одной на задачу.
var journalMu sync.Mutex

type journal struct{ path string }

type journalEntry struct {
	ID      string
	Volume  string
	Created time.Time
}

func openJournal(stateDir string) *journal {
	if stateDir == "" {
		return nil
	}
	return &journal{path: filepath.Join(stateDir, journalFile)}
}

func (j *journal) add(id, volume string) error {
	if j == nil {
		return nil
	}
	journalMu.Lock()
	defer journalMu.Unlock()
	entries, err := j.read()
	if err != nil {
		return err
	}
	entries = append(entries, journalEntry{ID: id, Volume: volume, Created: time.Now().UTC()})
	return j.write(entries)
}

func (j *journal) remove(id string) error {
	if j == nil {
		return nil
	}
	journalMu.Lock()
	defer journalMu.Unlock()
	entries, err := j.read()
	if err != nil {
		return err
	}
	kept := entries[:0]
	for _, entry := range entries {
		if !strings.EqualFold(entry.ID, id) {
			kept = append(kept, entry)
		}
	}
	return j.write(kept)
}

func (j *journal) list() ([]journalEntry, error) {
	if j == nil {
		return nil, nil
	}
	journalMu.Lock()
	defer journalMu.Unlock()
	return j.read()
}

func (j *journal) read() ([]journalEntry, error) {
	file, err := os.Open(j.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("прочитать журнал снимков: %w", err)
	}
	defer func() { _ = file.Close() }()

	var entries []journalEntry
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Split(strings.TrimSpace(scanner.Text()), "\t")
		if len(fields) < 2 || fields[0] == "" {
			continue
		}
		entry := journalEntry{ID: fields[0], Volume: fields[1]}
		if len(fields) > 2 {
			entry.Created, _ = time.Parse(time.RFC3339, fields[2])
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("прочитать журнал снимков: %w", err)
	}
	return entries, nil
}

// write переписывает журнал целиком через временный файл: оборванная запись не
// должна потерять запись о живом снимке.
func (j *journal) write(entries []journalEntry) error {
	var b strings.Builder
	for _, entry := range entries {
		fmt.Fprintf(&b, "%s\t%s\t%s\n", entry.ID, entry.Volume, entry.Created.Format(time.RFC3339))
	}
	tmp := j.path + ".part"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o640); err != nil {
		return fmt.Errorf("записать журнал снимков: %w", err)
	}
	if err := os.Rename(tmp, j.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("зафиксировать журнал снимков: %w", err)
	}
	return nil
}

// sweep удаляет снимки, оставшиеся в журнале. Зовётся на старте демона, пока
// ни одна задача не идёт: всё, что в журнале, — сироты.
//
// remove обязан считать успехом и «снимка уже нет» (удалили руками, том
// пересоздан). Не удалился — запись остаётся в журнале до следующего старта,
// ошибка уходит наверх.
func (j *journal) sweep(remove func(id string) error) ([]string, error) {
	entries, err := j.list()
	if err != nil {
		return nil, err
	}
	var (
		removed []string
		errs    []error
	)
	for _, entry := range entries {
		if err := remove(entry.ID); err != nil {
			errs = append(errs, fmt.Errorf("удалить снимок-сироту %s тома %s: %w", entry.ID, entry.Volume, err))
			continue
		}
		if err := j.remove(entry.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, entry.ID)
	}
	return removed, errors.Join(errs...)
}
