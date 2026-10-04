package pgdump

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// Живой прогон на настоящем PostgreSQL. Кластер поднимается временный —
// initdb + pg_ctl под текущим пользователем, без службы и без прав
// администратора — и убирается после теста.
//
//	ARCHIKON_PG_BIN=C:\.dev\.tools\postgres\bin go test ./internal/methods/pgdump/ -run Live -v
func TestLiveDumpVerifyRestore(t *testing.T) {
	bin := os.Getenv("ARCHIKON_PG_BIN")
	if bin == "" {
		t.Skip("живой прогон: ARCHIKON_PG_BIN — каталог bin портативного PostgreSQL")
	}
	ctx := context.Background()
	port := freePort(t)
	startCluster(t, bin, port)

	conn := sdk.ConnectionInfo{
		ConnDB: mustJSON(t, Config{Server: fmt.Sprintf("localhost port=%d", port), Database: "archikon_test", PgBinDir: bin}),
		// Не суперпользователь: отдельная роль бэкапа, как требует мастер §14.
		Creds: []byte(`{"user":"archikon_backup"}`),
	}
	// Роли как у 1С: база принадлежит роли, под которой работает 1С; бэкап —
	// отдельной ролью (pg_read_all_data, CREATEDB, член роли 1С — чтобы при
	// восстановлении отдать объекты их владельцу).
	psql(t, bin, port, "postgres", `CREATE ROLE onec LOGIN;
		CREATE DATABASE archikon_test OWNER onec;
		CREATE ROLE archikon_backup LOGIN CREATEDB IN ROLE pg_read_all_data, onec;`)
	psql(t, bin, port, "archikon_test", `SET ROLE onec;
		CREATE TABLE _document (id serial PRIMARY KEY, title text NOT NULL);
		INSERT INTO _document (title) SELECT 'Документ №' || g FROM generate_series(1, 5000) g;`)

	s := New()
	if res, err := s.Probe(ctx, conn); err != nil || res.Status != sdk.ProbeOK {
		t.Fatalf("probe: %+v %v", res, err)
	}

	var artifact bytes.Buffer
	res, err := s.Produce(ctx, conn, sdk.ProduceTarget{Writer: &artifact})
	if err != nil {
		t.Fatal(err)
	}
	if res.BytesWritten != int64(artifact.Len()) || !bytes.HasPrefix(artifact.Bytes(), []byte("PGDMP")) {
		t.Fatalf("архив custom не получен: %d байт, начало %q", artifact.Len(), artifact.Bytes()[:5])
	}

	ok, err := s.ValidateRestorability(ctx, conn, sdk.ArtifactSource{Reader: bytes.NewReader(artifact.Bytes())})
	if err != nil || !ok {
		t.Fatalf("целый архив не прошёл проверку: %v %v", ok, err)
	}
	broken := artifact.Bytes()[:artifact.Len()*2/3]
	if ok, err := s.ValidateRestorability(ctx, conn, sdk.ArtifactSource{Reader: bytes.NewReader(broken)}); err != nil || ok {
		t.Fatalf("оборванный архив: %v %v", ok, err)
	}

	file := filepath.Join(t.TempDir(), "point.dump")
	if err := os.WriteFile(file, artifact.Bytes(), 0o640); err != nil {
		t.Fatal(err)
	}
	// Рядом с живым оригиналом — новая база.
	if _, err := s.Restore(ctx, conn, sdk.ArtifactSource{LocalPath: file}, "archikon_test_copy", sdk.ModeSafeNewInstance); err != nil {
		t.Fatal(err)
	}
	if got := psql(t, bin, port, "archikon_test_copy", "SELECT count(*) FROM _document"); got != "5000" {
		t.Fatalf("в копии %s строк, ожидалось 5000", got)
	}
	// Владельцы — как у оригинала: база и таблицы принадлежат роли 1С, а не
	// роли бэкапа, которая их восстанавливала.
	if got := psql(t, bin, port, "postgres",
		"SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = 'archikon_test_copy'"); got != "onec" {
		t.Fatalf("владелец восстановленной базы %q, ожидался onec", got)
	}
	if got := psql(t, bin, port, "archikon_test_copy",
		"SELECT tableowner FROM pg_tables WHERE tablename = '_document'"); got != "onec" {
		t.Fatalf("владелец таблицы %q, ожидался onec", got)
	}
	// Безопасный режим не затирает.
	if _, err := s.Restore(ctx, conn, sdk.ArtifactSource{LocalPath: file}, "archikon_test_copy", sdk.ModeSafeNewInstance); err == nil {
		t.Fatal("безопасный режим затёр существующую базу")
	}

	// Откат на место: оригинал изменили — копия возвращает прежнее состояние.
	psql(t, bin, port, "archikon_test", "DELETE FROM _document WHERE id > 100")
	if _, err := s.Restore(ctx, conn, sdk.ArtifactSource{LocalPath: file}, "archikon_test", sdk.ModeDestructiveOverwrite); err != nil {
		t.Fatal(err)
	}
	if got := psql(t, bin, port, "archikon_test", "SELECT count(*) FROM _document"); got != "5000" {
		t.Fatalf("после отката %s строк, ожидалось 5000", got)
	}
	if got := psql(t, bin, port, "postgres", "SELECT count(*) FROM pg_database WHERE datname LIKE 'archikon_re%'"); got != "0" {
		t.Fatalf("остались временные базы восстановления: %s", got)
	}
}

func startCluster(t *testing.T, bin string, port int) {
	t.Helper()
	data := filepath.Join(t.TempDir(), "data")
	run(t, filepath.Join(bin, exe("initdb")), "-D", data, "-U", "postgres", "--auth=trust", "--encoding=UTF8", "--no-instructions")
	logFile := filepath.Join(t.TempDir(), "pg.log")
	// pg_ctl start порождает postgres, и тот наследует дескрипторы вывода: с
	// пайпом (CombinedOutput) ожидание не кончилось бы никогда. Вывод — в лог.
	start := exec.Command(filepath.Join(bin, exe("pg_ctl")), "-D", data, "-l", logFile,
		"-o", fmt.Sprintf("-p %d -c listen_addresses=localhost", port), "-w", "-t", "60", "start")
	if err := start.Run(); err != nil {
		raw, _ := os.ReadFile(logFile)
		t.Fatalf("pg_ctl start: %v\n%s", err, raw)
	}
	t.Cleanup(func() {
		_ = exec.Command(filepath.Join(bin, exe("pg_ctl")), "-D", data, "-m", "fast", "-w", "stop").Run()
	})
}

func psql(t *testing.T, bin string, port int, db, sql string) string {
	t.Helper()
	// SQL — через stdin в UTF-8: аргументы командной строки Windows отдаёт
	// psql в кодовой странице ОС, и кириллица в них доезжает до сервера битой.
	cmd := exec.Command(filepath.Join(bin, exe("psql")), "-X", "-q", "-A", "-t",
		"-h", "localhost", "-p", fmt.Sprint(port), "-U", "postgres", "-d", db, "-v", "ON_ERROR_STOP=1", "-f", "-")
	cmd.Env = append(os.Environ(), "PGCLIENTENCODING=UTF8")
	cmd.Stdin = bytes.NewBufferString(sql)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql %s: %v\n%s", sql, err, out)
	}
	return string(bytes.TrimSpace(out))
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	done := make(chan struct{})
	var out []byte
	var err error
	go func() { out, err = cmd.CombinedOutput(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Minute):
		_ = cmd.Process.Kill()
		t.Fatalf("%s завис", filepath.Base(name))
	}
	if err != nil {
		t.Fatalf("%s: %v\n%s", filepath.Base(name), err, out)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
