package onec

import (
	"errors"
	"testing"
)

func TestFileDirFromPlatformConnectString(t *testing.T) {
	cases := map[string]string{
		`File="C:\Users\mal\Documents\1C\DemoTrd";`:      `C:\Users\mal\Documents\1C\DemoTrd`,
		`file = "D:\bases\buh"`:                          `D:\bases\buh`,
		`File="\\fs\share\1c\buh";Usr="admin";`:          `\\fs\share\1c\buh`,
		`Usr="a;b";File="D:\с пробелом и ""кавычкой""";`: `D:\с пробелом и "кавычкой"`,
		`File=D:\bases\buh;`:                             `D:\bases\buh`,
	}
	for connect, want := range cases {
		got, err := FileDir(connect)
		if err != nil {
			t.Fatalf("%s: %v", connect, err)
		}
		if got != want {
			t.Fatalf("%s: получено %q, ожидалось %q", connect, got, want)
		}
	}
}

func TestClientServerConnectIsNotFile(t *testing.T) {
	if _, err := FileDir(`Srvr="srv:1541";Ref="buh";`); !errors.Is(err, ErrNotFileInfobase) {
		t.Fatalf("клиент-серверная строка принята за файловую: %v", err)
	}
	if _, err := FileDir(""); !errors.Is(err, ErrNotFileInfobase) {
		t.Fatalf("пустая строка принята за файловую: %v", err)
	}
}

func TestBrokenConnectStringRejected(t *testing.T) {
	for _, connect := range []string{`File="D:\незакрыто`, `просто текст`} {
		if _, err := FileDir(connect); err == nil || errors.Is(err, ErrNotFileInfobase) {
			t.Fatalf("%q: ожидалась ошибка разбора, получено %v", connect, err)
		}
	}
}

// Писатель и читатель формата обязаны сходиться: сканер пишет, стратегия читает.
func TestFileConnectRoundTrip(t *testing.T) {
	for _, dir := range []string{`C:\Users\mal\Documents\1C\DemoTrd`, `\\fs\share\"странно"`, `D:\a;b`} {
		got, err := FileDir(FileConnect(dir))
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		if got != dir {
			t.Fatalf("круг не замкнулся: %q → %q", dir, got)
		}
	}
}
