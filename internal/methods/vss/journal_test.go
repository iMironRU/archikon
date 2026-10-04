package vss

import (
	"errors"
	"reflect"
	"testing"
)

func journalIDs(t *testing.T, j *journal) []string {
	t.Helper()
	entries, err := j.list()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}

func TestJournalTracksIssuedSnapshots(t *testing.T) {
	j := openJournal(t.TempDir())
	for _, id := range []string{"{A}", "{B}", "{C}"} {
		if err := j.add(id, `C:\`); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.remove("{b}"); err != nil { // ID GUID — без учёта регистра
		t.Fatal(err)
	}
	if got := journalIDs(t, j); !reflect.DeepEqual(got, []string{"{A}", "{C}"}) {
		t.Fatalf("в журнале %v", got)
	}
}

// Убитый посреди копии демон оставляет постоянный снимок. На старте его
// убирают по журналу; неудалившийся остаётся в журнале до следующего раза.
func TestSweepRemovesOrphansAndKeepsFailures(t *testing.T) {
	j := openJournal(t.TempDir())
	for _, id := range []string{"{A}", "{B}", "{C}"} {
		if err := j.add(id, `D:\`); err != nil {
			t.Fatal(err)
		}
	}
	var asked []string
	removed, err := j.sweep(func(id string) error {
		asked = append(asked, id)
		if id == "{B}" {
			return errors.New("VSS занят")
		}
		return nil
	})
	if err == nil {
		t.Fatal("неудача уборки проглочена")
	}
	if !reflect.DeepEqual(asked, []string{"{A}", "{B}", "{C}"}) {
		t.Fatalf("уборка спросила %v", asked)
	}
	if !reflect.DeepEqual(removed, []string{"{A}", "{C}"}) {
		t.Fatalf("убраны %v", removed)
	}
	if got := journalIDs(t, j); !reflect.DeepEqual(got, []string{"{B}"}) {
		t.Fatalf("после уборки в журнале %v", got)
	}
}

func TestNoJournalWithoutStateDir(t *testing.T) {
	j := openJournal("")
	if err := j.add("{A}", `C:\`); err != nil {
		t.Fatal(err)
	}
	removed, err := j.sweep(func(string) error { t.Fatal("уборка без журнала"); return nil })
	if err != nil || removed != nil {
		t.Fatalf("уборка без журнала: %v %v", removed, err)
	}
}
