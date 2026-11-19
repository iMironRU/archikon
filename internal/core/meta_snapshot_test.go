package core

import (
	"strings"
	"testing"

	"github.com/archikon/archikon/pkg/sdk"
)

// Снимок тома у файловой базы 1С всегда crash-consistent. Оператор должен
// узнать об этом из meta.yml, а не из опыта после восстановления.
func TestMetaRecordsSnapshotFacts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		facts sdk.SnapFacts
		want  string
	}{
		{
			name:  "база была открыта",
			facts: sdk.SnapFacts{Mode: "crash-consistent", InUse: true},
			want:  "может предложить тестирование и исправление",
		},
		{
			name:  "база была закрыта",
			facts: sdk.SnapFacts{Mode: "crash-consistent", InUse: false},
			want:  "реиндексация не ожидается",
		},
		{
			name:  "запись останавливали",
			facts: sdk.SnapFacts{Mode: "crash-consistent", Paused: true},
			want:  "не потребует реиндексации",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := Meta{Backup: MetaBackup{Class: "SNAPSHOT", Method: "vss"}}
			m.Backup.Snapshot = &MetaSnapshot{
				Mode: tc.facts.Mode, Paused: tc.facts.Paused, InUse: tc.facts.InUse,
				Note: snapshotNote(tc.facts),
			}
			raw, err := m.Marshal()
			if err != nil {
				t.Fatalf("yaml: %v", err)
			}
			got := string(raw)
			if !strings.Contains(got, "snapshot:") || !strings.Contains(got, tc.want) {
				t.Fatalf("в meta.yml нет фактов снимка (%q):\n%s", tc.want, got)
			}
		})
	}
}

// Без фактов блок не появляется: у клиент-серверных баз его нет вовсе.
func TestMetaOmitsSnapshotWhenUnknown(t *testing.T) {
	m := Meta{Backup: MetaBackup{Class: "PHYSICAL", Method: "mssql_native"}}
	raw, err := m.Marshal()
	if err != nil {
		t.Fatalf("yaml: %v", err)
	}
	if strings.Contains(string(raw), "snapshot") {
		t.Fatalf("пустой блок снимка попал в meta.yml:\n%s", raw)
	}
}
