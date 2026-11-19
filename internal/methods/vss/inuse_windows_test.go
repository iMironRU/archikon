//go:build windows

package vss

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Открыта ли база — факт для meta.yml, а не запрет копирования: снимок тома
// снимается и с открытой базы. Проверяем обе стороны: свободный файл и файл,
// который кто-то держит монопольно (так его держит 1С).
func TestInfobaseInUse(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DatabaseFile)
	if err := os.WriteFile(path, []byte("1CD"), 0o644); err != nil {
		t.Fatal(err)
	}
	if infobaseInUse(path) {
		t.Fatal("свободная база считается открытой")
	}

	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("монопольно открыть не удалось: %v", err)
	}
	defer windows.CloseHandle(h)

	if !infobaseInUse(path) {
		t.Fatal("база, открытая монопольно, считается свободной")
	}

	// Отсутствующий файл — это не «занято»: базы может не быть вовсе.
	if infobaseInUse(filepath.Join(dir, "нет-такого.1CD")) {
		t.Fatal("отсутствующий файл считается открытой базой")
	}
}
