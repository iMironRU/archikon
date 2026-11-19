package api

import (
	"os"
	"path/filepath"
	"testing"
)

// Размер файловой базы берётся из файла 1Cv8.1CD, а не из настроек.
func TestFileBaseSize(t *testing.T) {
	dir := t.TempDir()
	if got := fileBaseSize(dir); got != 0 {
		t.Fatalf("пустой каталог: ожидалось 0, получено %d", got)
	}
	path := filepath.Join(dir, "1Cv8.1CD")
	if err := os.WriteFile(path, make([]byte, 4242), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := fileBaseSize(dir); got != 4242 {
		t.Fatalf("ожидалось 4242, получено %d", got)
	}
	// Клиент-серверная база координатой содержит строку подключения, а не
	// каталог: функция обязана вернуть 0, а не падать.
	if got := fileBaseSize("win-jmpm6d8fvgs:1433/buh_002"); got != 0 {
		t.Fatalf("строка подключения: ожидалось 0, получено %d", got)
	}
	if got := fileBaseSize(""); got != 0 {
		t.Fatalf("пустая координата: ожидалось 0, получено %d", got)
	}
}
