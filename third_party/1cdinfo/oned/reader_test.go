package oned

import (
	"os"
	"testing"
)

// Живая проверка на настоящей базе 8.3.8. Фикстура в репозиторий не кладётся
// (она из чужого набора тестов), поэтому тест включается переменной окружения:
//
//	ARCHIKON_1CD_FIXTURE=/path/to/1Cv8.1CD go test ./...
//
// Ожидаемое имя сверяется по переменной ARCHIKON_1CD_EXPECT (по умолчанию пусто —
// проверяем только, что разбор прошёл и имя непустое).
func TestReadRealBase(t *testing.T) {
	path := os.Getenv("ARCHIKON_1CD_FIXTURE")
	if path == "" {
		t.Skip("нет фикстуры: задайте ARCHIKON_1CD_FIXTURE")
	}
	info, err := Read(path)
	if err != nil {
		t.Fatalf("открыть: %v", err)
	}
	if info.Err != "" {
		t.Fatalf("разбор: %s", info.Err)
	}
	if info.ConfigName == "" {
		t.Fatalf("имя конфигурации пусто: %+v", info)
	}
	if want := os.Getenv("ARCHIKON_1CD_EXPECT"); want != "" && info.ConfigName != want {
		t.Fatalf("имя %q, ожидалось %q", info.ConfigName, want)
	}
	t.Logf("формат %s, таблиц %d, конфигурация %q %q", info.FormatVersion, info.TableCount, info.ConfigName, info.ConfigVersion)
}
