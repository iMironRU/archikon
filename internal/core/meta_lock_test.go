package core

import (
	"strings"
	"testing"
	"time"
)

// Точка на неизменяемом приёмнике обязана говорить об этом в meta.yml: иначе
// оператор, разбирая «почему копия не удаляется», не найдёт ответа в самом
// артефакте, а полезет в конфигурацию назначения.
func TestMetaRecordsLock(t *testing.T) {
	until := time.Date(2027, 6, 6, 3, 12, 44, 0, time.UTC)
	m := Meta{
		PointID: "p-1",
		Source:  MetaSource{NativeID: "s-1", Name: "buh_004", Engine: "MSSQL"},
		Backup: MetaBackup{
			Class: "PHYSICAL", CreatedAt: until.Add(-200 * 24 * time.Hour), SizeBytes: 10,
			Method: "mssql_native", Encrypted: true,
			Immutable: true, LockMode: "COMPLIANCE", RetainUntil: &until,
		},
		TaskID: "t-1",
		Policy: MetaPolicy{ID: "pol-1", Version: 2},
	}
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"immutable: true", "lock_mode: COMPLIANCE", "retain_until: 2027-06-06"} {
		if !strings.Contains(text, want) {
			t.Fatalf("в meta.yml нет %q:\n%s", want, text)
		}
	}
}

// Без блокировки полей быть не должно: пустое «immutable» читалось бы как
// обещание, которого никто не давал.
func TestMetaOmitsLockWhenAbsent(t *testing.T) {
	m := Meta{PointID: "p-2", Backup: MetaBackup{Class: "SNAPSHOT", Method: "vss"}}
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "immutable") || strings.Contains(string(raw), "retain_until") {
		t.Fatalf("лишние поля блокировки:\n%s", raw)
	}
}
