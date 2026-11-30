package pgdump

import (
	"context"
	"strings"
	"testing"

	"github.com/archikon/archikon/pkg/sdk"
)

func TestParseAddressAsPlatformWritesIt(t *testing.T) {
	cases := []struct {
		connDB string
		host   string
		port   int
	}{
		{`{"server":"pg-srv","database":"buh"}`, "pg-srv", 5432},
		{`{"server":"pg-srv port=5433","database":"buh"}`, "pg-srv", 5433},
		{`{"server":"localhost:5434","database":"buh"}`, "localhost", 5434},
		{`{"server":".","database":"buh"}`, "localhost", 5432},
		{`{"server":"pg-srv","database":"buh","port":6543}`, "pg-srv", 6543},
	}
	for _, tc := range cases {
		_, p, err := parse(sdk.ConnectionInfo{ConnDB: tc.connDB})
		if err != nil {
			t.Fatalf("%s: %v", tc.connDB, err)
		}
		if p.Host != tc.host || p.Port != tc.port {
			t.Fatalf("%s → %s:%d, ожидалось %s:%d", tc.connDB, p.Host, p.Port, tc.host, tc.port)
		}
	}
	if _, _, err := parse(sdk.ConnectionInfo{ConnDB: `{"server":"pg-srv"}`}); err == nil {
		t.Fatal("подключение без имени базы принято")
	}
}

// Секрет — только в окружении дочернего процесса: аргументы командной строки
// видит вся машина через список процессов.
func TestPasswordNeverInArguments(t *testing.T) {
	p := connParams{Host: "pg-srv", Port: 5432, User: "archikon_backup", Password: "секрет-пароль"}
	cmd := command(context.Background(), "pg_dump", p, "buh", dumpArgs()...)
	for _, arg := range cmd.Args {
		if strings.Contains(arg, "секрет") {
			t.Fatalf("пароль в аргументах: %v", cmd.Args)
		}
	}
	var hasPassword, hasHost bool
	for _, kv := range cmd.Env {
		hasPassword = hasPassword || kv == "PGPASSWORD=секрет-пароль"
		hasHost = hasHost || kv == "PGHOST=pg-srv"
	}
	if !hasPassword || !hasHost {
		t.Fatal("подключение не передано окружением")
	}
}

// Чужой PGHOST в окружении демона не должен увести копию на другой сервер.
func TestForeignPGEnvironmentIgnored(t *testing.T) {
	t.Setenv("PGHOST", "чужой-сервер")
	t.Setenv("PGPASSWORD", "чужой-пароль")
	cmd := command(context.Background(), "pg_dump", connParams{Host: "pg-srv", Port: 5432}, "buh")
	for _, kv := range cmd.Env {
		if strings.Contains(kv, "чужой") {
			t.Fatalf("чужая переменная окружения дошла до утилиты: %s", kv)
		}
	}
}

func TestDumpIsCustomFormatWithLockTimeout(t *testing.T) {
	args := strings.Join(dumpArgs(), " ")
	for _, want := range []string{"--format=custom", "--no-password", "--lock-wait-timeout="} {
		if !strings.Contains(args, want) {
			t.Fatalf("в аргументах pg_dump нет %s: %s", want, args)
		}
	}
}

func TestCreateDatabaseKeepsLocaleAndQuotes(t *testing.T) {
	got := createDatabaseSQL(`buh"; DROP DATABASE x; --`, dbProps{Encoding: "UTF8", Collate: "ru_RU.UTF-8", CType: "ru'RU"})
	if !strings.Contains(got, `"buh""; DROP DATABASE x; --"`) {
		t.Fatalf("имя базы не экранировано: %s", got)
	}
	for _, want := range []string{"TEMPLATE template0", "ENCODING 'UTF8'", "LC_COLLATE 'ru_RU.UTF-8'", "LC_CTYPE 'ru''RU'"} {
		if !strings.Contains(got, want) {
			t.Fatalf("нет %q: %s", want, got)
		}
	}
}

func TestVersionParsing(t *testing.T) {
	if m := rxToolVersion.FindSubmatch([]byte("pg_dump (PostgreSQL) 18.6")); m == nil || string(m[1]) != "18" {
		t.Fatalf("версия pg_dump не разобрана: %q", m)
	}
	for num, want := range map[int]int{180006: 18, 160004: 16, 90624: 9} {
		if got := serverMajor(num); got != want {
			t.Fatalf("server_version_num %d → %d, ожидалось %d", num, got, want)
		}
	}
}

// Нет утилит — это DEGRADED с понятной причиной до всякого подключения.
func TestProbeWithoutToolsIsDegraded(t *testing.T) {
	res, err := New().Probe(context.Background(), sdk.ConnectionInfo{
		ConnDB: `{"server":"localhost","database":"buh","pg_bin_dir":"C:\\нет-такого-каталога"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != sdk.ProbeDegraded || len(res.Reasons) == 0 || !strings.Contains(res.Reasons[0], "pg_bin_dir") && !strings.Contains(res.Reasons[0], "утилиты") {
		t.Fatalf("probe без утилит: %+v", res)
	}
}

func TestManifest(t *testing.T) {
	m := New().Manifest()
	if m.ClassType != sdk.ClassLogical || m.ConsistencyLevel != sdk.ConsistencyApplication || !m.SupportsStreaming {
		t.Fatalf("манифест расходится с мастером §8.1: %+v", m)
	}
	if m.ProvidesLineage {
		t.Fatal("у PostgreSQL нет внешней родословной (§6.1)")
	}
	if m.VerifyRequiresFile || !m.RestoreRequiresFile {
		t.Fatal("verify — потоком, restore — из файла (хеш до записи в СУБД)")
	}
}

// Заголовок архива: версия сервера-источника и версия pg_restore.
//
// Проверка восстановлением читает архив, поэтому шла и при старом pg_restore;
// настоящее восстановление отказывало на середине, уже создав временную базу.
func TestParseDumpedMajor(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
		ok   bool
	}{
		{"обычный заголовок", ";     Dumped from database version 16.3\n;     Dumped by pg_dump version 16.3", 16, true},
		{"десятая версия", "Dumped from database version 10.23", 10, true},
		{"нет строки", ";     Dumped by pg_dump version 16.3", 0, false},
		{"мусор", "", 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := parseDumpedMajor([]byte(c.in))
			if ok != c.ok || got != c.want {
				t.Fatalf("parseDumpedMajor(%q) = %d,%v; ожидалось %d,%v", c.in, got, ok, c.want, c.ok)
			}
		})
	}
}
