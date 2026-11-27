//go:build linux

package vss

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Снимок на Linux без ZFS — копия каталога. Проверяем, что копия полная и что
// Release за собой убирает: иначе каждая копия оставляла бы на диске дубль базы.
func TestCopySnapshotCopiesAndCleans(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	baseDir := filepath.Join(root, "bases", "Бух")
	if err := os.MkdirAll(filepath.Join(baseDir, "1Cv8FTxt"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "1Cv8.1CD"), []byte("заголовок базы"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "1Cv8FTxt", "часть.txt"), []byte("текст"), 0o640); err != nil {
		t.Fatal(err)
	}

	snap, err := copyDirectorySnapshot(context.Background(), stateDir, baseDir)
	if err != nil {
		t.Fatalf("снимок: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(snap.Path(), "1Cv8.1CD"))
	if err != nil {
		t.Fatalf("в снимке нет базы: %v", err)
	}
	if string(body) != "заголовок базы" {
		t.Fatalf("содержимое не совпало: %q", body)
	}
	if _, err := os.Stat(filepath.Join(snap.Path(), "1Cv8FTxt", "часть.txt")); err != nil {
		t.Fatalf("вложенный каталог не скопирован: %v", err)
	}

	path := snap.Path()
	if err := snap.Release(); err != nil {
		t.Fatalf("освободить: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("снимок остался на диске: %v", err)
	}
}

// Проверка доступности снимков на Linux: путь есть всегда, отказ невозможен —
// иначе pre-flight отправлял бы оператора искать причину, которой нет.
func TestLinuxSnapshotterAlwaysAvailable(t *testing.T) {
	if err := platformSnapshotter(t.TempDir()).Check(); err != nil {
		t.Fatalf("ожидалось, что снимок доступен через копию: %v", err)
	}
}

// Остатки прерванных снимков убираются на старте: иначе одна упавшая задача
// съедала бы место размером с базу.
func TestSweepRemovesStaging(t *testing.T) {
	stateDir := t.TempDir()
	left := filepath.Join(stateDir, "staging", "snapshot-123456")
	if err := os.MkdirAll(left, 0o750); err != nil {
		t.Fatal(err)
	}
	removed, err := SweepOrphanSnapshots(stateDir)
	if err != nil {
		t.Fatalf("уборка: %v", err)
	}
	if len(removed) == 0 {
		t.Fatal("брошенный каталог не убран")
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatalf("каталог остался: %v", err)
	}
}
