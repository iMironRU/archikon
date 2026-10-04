//go:build windows

package vss

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Живой снимок тома. Снимает настоящую теневую копию, поэтому включается явно
// и только в повышенном процессе:
//
//	ARCHIKON_VSS_LIVE=1 go test ./internal/methods/vss/ -run Live -v
//
// (из консоли «от имени администратора»).
func TestLiveSnapshotFreezesDirectory(t *testing.T) {
	if os.Getenv("ARCHIKON_VSS_LIVE") != "1" {
		t.Skip("живой снимок тома: ARCHIKON_VSS_LIVE=1 в повышенной консоли")
	}
	stateDir := t.TempDir()
	snapshots := platformSnapshotter(stateDir)
	if err := snapshots.Check(); err != nil {
		t.Skip(err)
	}

	dir := makeInfobase(t)
	snap, err := snapshots.Snapshot(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			_ = snap.Release()
		}
	}()

	if ids := journalIDs(t, openJournal(stateDir)); len(ids) != 1 {
		t.Fatalf("снимок не записан в журнал: %v", ids)
	}

	// Пользователь работает дальше — снимок этого не видит (инв. 17).
	putFile(t, filepath.Join(dir, DatabaseFile), infobaseBytes(5, 0xCD))
	frozen, err := os.ReadFile(filepath.Join(snap.Path(), DatabaseFile))
	if err != nil {
		t.Fatalf("прочитать базу из снимка %s: %v", snap.Path(), err)
	}
	if !bytes.Equal(frozen, infobaseBytes(3, 0xAB)) {
		t.Fatal("в снимке не то состояние, что было на момент снятия")
	}

	// Вся копия из снимка — штатным путём стратегии.
	var artifact bytes.Buffer
	if err := writeArchive(context.Background(), snap.Path(), &artifact); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(tarEntries(t, artifact.Bytes())[DatabaseFile], infobaseBytes(3, 0xAB)) {
		t.Fatal("архив из снимка не совпал с замороженной базой")
	}

	if err := snap.Release(); err != nil {
		t.Fatal(err)
	}
	released = true
	if err := snap.Release(); err != nil {
		t.Fatalf("повторное освобождение не безопасно: %v", err)
	}
	if ids := journalIDs(t, openJournal(stateDir)); len(ids) != 0 {
		t.Fatalf("освобождённый снимок остался в журнале: %v", ids)
	}
	if _, err := os.Stat(filepath.Join(snap.Path(), DatabaseFile)); err == nil {
		t.Fatal("снимок после освобождения всё ещё читается")
	}
}
