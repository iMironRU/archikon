package pgdump

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// Утилиты PostgreSQL. Снимает и восстанавливает копию не стратегия, а
// официальные pg_dump/pg_restore: формат custom — их формат, и читать его
// должен тот же код, что писал.

var errToolNotFound = errors.New("не найдены утилиты PostgreSQL")

// tools — найденные pg_dump и pg_restore.
type tools struct {
	dump, restore string
}

// findTools ищет утилиты: в каталоге из настроек метода (pg_bin_dir), иначе
// в PATH. Версия pg_dump обязана быть не младше сервера — это проверяет Probe.
func findTools(binDir string) (tools, error) {
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	if binDir != "" {
		t := tools{dump: filepath.Join(binDir, "pg_dump"+exe), restore: filepath.Join(binDir, "pg_restore"+exe)}
		for _, path := range []string{t.dump, t.restore} {
			if _, err := os.Stat(path); err != nil {
				return tools{}, fmt.Errorf("%w в %s: %v", errToolNotFound, binDir, err)
			}
		}
		return t, nil
	}
	dump, err := exec.LookPath("pg_dump")
	if err != nil {
		return tools{}, fmt.Errorf("%w в PATH — укажите pg_bin_dir в настройках метода", errToolNotFound)
	}
	restore, err := exec.LookPath("pg_restore")
	if err != nil {
		return tools{}, fmt.Errorf("%w (pg_restore) в PATH — укажите pg_bin_dir в настройках метода", errToolNotFound)
	}
	return tools{dump: dump, restore: restore}, nil
}

var rxToolVersion = regexp.MustCompile(`\(PostgreSQL\)\s+(\d+)`)

// toolMajor — старший номер версии утилиты (`pg_dump (PostgreSQL) 18.6` → 18).
func toolMajor(ctx context.Context, path string) (int, error) {
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return 0, fmt.Errorf("узнать версию %s: %w", filepath.Base(path), err)
	}
	match := rxToolVersion.FindSubmatch(out)
	if match == nil {
		return 0, fmt.Errorf("не разобрать версию %s: %q", filepath.Base(path), strings.TrimSpace(string(out)))
	}
	return strconv.Atoi(string(match[1]))
}

var rxDumpedFrom = regexp.MustCompile(`Dumped from database version (\d+)`)

// parseDumpedMajor — старшая версия сервера из заголовка архива.
// pg_restore --list печатает её так: «;     Dumped from database version 16.3».
func parseDumpedMajor(out []byte) (int, bool) {
	match := rxDumpedFrom.FindSubmatch(out)
	if match == nil {
		return 0, false
	}
	major, err := strconv.Atoi(string(match[1]))
	if err != nil || major <= 0 {
		return 0, false
	}
	return major, true
}

// archiveMajor — версия сервера, из которого снята копия, из её заголовка.
func archiveMajor(ctx context.Context, restore, path string) (int, bool, error) {
	out, err := exec.CommandContext(ctx, restore, "--list", path).Output()
	if err != nil {
		return 0, false, fmt.Errorf("прочитать заголовок копии %s: %w", filepath.Base(path), err)
	}
	major, ok := parseDumpedMajor(out)
	return major, ok, nil
}

// ensureRestoreTool — pg_restore обязан быть не младше сервера, из которого снята
// копия. Иначе проверка восстановления проходит (она читает архив), а настоящее
// восстановление отказывает на середине — уже после создания временной базы.
func ensureRestoreTool(ctx context.Context, restore, path string) error {
	tool, err := toolMajor(ctx, restore)
	if err != nil {
		return err
	}
	server, ok, err := archiveMajor(ctx, restore, path)
	if err != nil {
		return err
	}
	if !ok {
		// Заголовка нет (очень старый формат) — не выдумываем отказ: пусть решает
		// сама утилита.
		return nil
	}
	if server > tool {
		return fmt.Errorf(
			"pg_restore %d младше сервера, из которого снята копия (%d): поставьте утилиты PostgreSQL %d или новее",
			tool, server, server)
	}
	return nil
}

// serverMajor — старший номер версии сервера из server_version_num:
// 180006 → 18, 90624 → 9 (до 10-й версии старшим считалось «9.6», но pg_dump
// сравнивает по первой цифре, и этого достаточно).
func serverMajor(versionNum int) int { return versionNum / 10000 }

// command собирает запуск утилиты. Подключение — переменными окружения,
// пароль — PGPASSWORD: в аргументах его увидела бы вся машина через список
// процессов. Чужие PG*-переменные окружения демона отбрасываются, чтобы
// случайный PGHOST не увёл копию на другой сервер.
func command(ctx context.Context, path string, conn connParams, database string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	env := make([]string, 0, len(os.Environ())+8)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(strings.ToUpper(kv), "PG") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"PGHOST="+conn.Host,
		"PGPORT="+strconv.Itoa(conn.Port),
		"PGDATABASE="+database,
		"PGCONNECT_TIMEOUT=30",
		"PGAPPNAME=archikon",
		"PGSSLMODE=prefer",
		// Сообщения сервера — в UTF-8, собственные сообщения утилиты — без
		// перевода: иначе gettext пишет их в кодовой странице консоли, и в
		// алерт уходят кракозябры.
		"PGCLIENTENCODING=UTF8",
		"LC_MESSAGES=C",
	)
	if conn.User != "" {
		env = append(env, "PGUSER="+conn.User)
	}
	if conn.Password != "" {
		env = append(env, "PGPASSWORD="+conn.Password)
	}
	cmd.Env = env
	return cmd
}

// tailBuffer держит хвост stderr утилиты — для текста ошибки. Весь вывод
// хранить незачем: pg_restore на большой базе пишет много.
type tailBuffer struct {
	buf bytes.Buffer
	max int
}

func newTail() *tailBuffer { return &tailBuffer{max: 8 << 10} }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf.Write(p)
	if over := t.buf.Len() - t.max; over > 0 {
		t.buf.Next(over)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return strings.TrimSpace(t.buf.String()) }

// toolError — понятная ошибка утилиты: код выхода и хвост её сообщения.
func toolError(what string, err error, stderr *tailBuffer) error {
	if msg := stderr.String(); msg != "" {
		return fmt.Errorf("%s: %w: %s", what, err, msg)
	}
	return fmt.Errorf("%s: %w", what, err)
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// readRecorder запоминает ошибку нижележащего потока — чтобы отличить
// «оборвалось чтение» от «прочиталось, но это не копия».
type readRecorder struct {
	r   io.Reader
	err error
}

func (r *readRecorder) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}
