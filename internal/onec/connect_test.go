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

func TestSplitDBServerAsPlatformWritesIt(t *testing.T) {
	cases := []struct{ in, host, instance, port string }{
		{`.\SQLEXPRESS`, ".", "SQLEXPRESS", ""},
		{`SRV-SQL\SQL2022,1433`, "SRV-SQL", "SQL2022", "1433"},
		{`srv-sql,14330`, "srv-sql", "", "14330"},
		{`tcp:srv-sql,1433`, "srv-sql", "", "1433"},
		{` localhost `, "localhost", "", ""},
		{`(local)`, "(local)", "", ""},
	}
	for _, tc := range cases {
		host, instance, port := SplitDBServer(tc.in)
		if host != tc.host || instance != tc.instance || port != tc.port {
			t.Fatalf("%q → %q %q %q, ожидалось %q %q %q", tc.in, host, instance, port, tc.host, tc.instance, tc.port)
		}
	}
	for _, local := range []string{".", "(local)", "LOCALHOST", "127.0.0.1"} {
		if !IsLoopbackHost(local) {
			t.Fatalf("%q не признан локальным", local)
		}
	}
	if IsLoopbackHost("srv-sql") {
		t.Fatal("сетевое имя признано локальным")
	}
}

func TestSplitPGServerAsPlatformWritesIt(t *testing.T) {
	cases := []struct{ in, host, port string }{
		{`pg-srv`, "pg-srv", ""},
		{`pg-srv port=5433`, "pg-srv", "5433"},
		{`localhost  PORT=5434`, "localhost", "5434"},
		{`pg-srv:5435`, "pg-srv", "5435"},
	}
	for _, tc := range cases {
		host, port := SplitPGServer(tc.in)
		if host != tc.host || port != tc.port {
			t.Fatalf("%q → %q %q, ожидалось %q %q", tc.in, host, port, tc.host, tc.port)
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
