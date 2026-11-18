package core

import (
	"strings"
	"testing"
)

// Конфигурация в meta.yml: архив должен сам объяснять, что внутри, —
// иначе через год «Колос» останется просто набором файлов.
func TestMetaRecordsConfiguration(t *testing.T) {
	m := Meta{Source: MetaSource{
		NativeID:      "src-1",
		Name:          "Колос",
		Engine:        "vss",
		Coordinate:    `C:\Base1C\Колос`,
		DataCategory:  "ACCOUNTING",
		Configuration: "БухгалтерияПредприятия 3.0.145.19",
	}}
	got, err := m.Marshal()
	if err != nil {
		t.Fatalf("yaml: %v", err)
	}
	if !strings.Contains(string(got), "configuration: БухгалтерияПредприятия 3.0.145.19") {
		t.Fatalf("в meta.yml нет конфигурации:\n%s", got)
	}
}

// Пустая конфигурация не должна появляться в meta.yml пустым ключом:
// «не читали» и «в базе нет» — не одно и то же, и выдумывать нечего.
func TestMetaOmitsEmptyConfiguration(t *testing.T) {
	m := Meta{Source: MetaSource{NativeID: "src-2", Name: "upr_001", Engine: "mssql_native"}}
	got, err := m.Marshal()
	if err != nil {
		t.Fatalf("yaml: %v", err)
	}
	if strings.Contains(string(got), "configuration") {
		t.Fatalf("пустая конфигурация попала в meta.yml:\n%s", got)
	}
}
