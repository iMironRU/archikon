package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Демон обязан нести базу часовых поясов в себе: на сервере без Go другой
// базы нет, и планировщик с поясами политик встал бы целиком.
//
// Проверяем как на чистом сервере: бинарник собирается с -trimpath (путь к Go
// не зашит) и запускается без GOROOT и ZONEINFO — только встроенная база.
func TestDaemonCarriesTimezoneDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("сборка демона — не для -short")
	}
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `_ "time/tzdata"`) {
		t.Fatal("main.go не встраивает time/tzdata")
	}

	// Отдельная программа с тем же импортом — чтобы проверить поведение на
	// «чистой» машине, не поднимая демон целиком.
	dir := t.TempDir()
	prog := `package main

import (
	"fmt"
	"os"
	"time"
	_ "time/tzdata"
)

func main() {
	if _, err := time.LoadLocation("Asia/Yekaterinburg"); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(prog), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module tzcheck\n\ngo 1.26\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "tz")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	build := exec.Command("go", "build", "-trimpath", "-o", exe, ".")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("сборка: %v\n%s", err, out)
	}

	run := exec.Command(exe)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "GOROOT=") && !strings.HasPrefix(strings.ToUpper(kv), "ZONEINFO=") {
			run.Env = append(run.Env, kv)
		}
	}
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("на чистой машине пояс не найден: %v\n%s", err, out)
	}
}
