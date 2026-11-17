// Package onec — факты о платформе 1С, нужные и сканеру, и стратегиям:
// формат строки подключения.
//
// Сканер пишет строку подключения как observed-факт (design-doc §1.2),
// стратегия читает её, чтобы найти базу. Знание формата держится в одном
// месте, чтобы писатель и читатель не разошлись.
package onec

import (
	"errors"
	"fmt"
	"strings"
)

// ErrNotFileInfobase — в строке подключения нет пути к файловой базе.
var ErrNotFileInfobase = errors.New("не файловая база: в строке подключения нет File=")

// ParseConnect разбирает строку подключения 1С: пары `Ключ=Значение` через `;`,
// значение в кавычках или без, кавычка внутри удваивается. Ключи приводятся к
// нижнему регистру: платформа читает их без учёта регистра.
func ParseConnect(s string) (map[string]string, error) {
	params := map[string]string{}
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ';' || s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			return nil, fmt.Errorf("строка подключения 1С: нет «=» после %q", s[i:])
		}
		key := strings.ToLower(strings.TrimSpace(s[i : i+eq]))
		i += eq + 1
		for i < len(s) && s[i] == ' ' {
			i++
		}

		var value strings.Builder
		if i < len(s) && s[i] == '"' {
			i++
			closed := false
			for i < len(s) {
				if s[i] == '"' {
					if i+1 < len(s) && s[i+1] == '"' {
						value.WriteByte('"')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				value.WriteByte(s[i])
				i++
			}
			if !closed {
				return nil, fmt.Errorf("строка подключения 1С: незакрытая кавычка у %q", key)
			}
		} else {
			end := strings.IndexByte(s[i:], ';')
			if end < 0 {
				end = len(s) - i
			}
			value.WriteString(strings.TrimSpace(s[i : i+end]))
			i += end
		}
		params[key] = value.String()
	}
	return params, nil
}

// FileDir достаёт каталог файловой базы из строки подключения.
func FileDir(connect string) (string, error) {
	params, err := ParseConnect(connect)
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(params["file"])
	if dir == "" {
		return "", ErrNotFileInfobase
	}
	return dir, nil
}

// SplitDBServer разбирает адрес СУБД так, как его пишет 1С в реестре кластера и
// в строке подключения: `host\instance,port`, любая часть кроме хоста может
// отсутствовать. Префикс протокола (`tcp:`) отбрасывается.
func SplitDBServer(server string) (host, instance, port string) {
	server = strings.TrimSpace(server)
	if i := strings.Index(server, ":"); i > 0 && strings.EqualFold(server[:i], "tcp") {
		server = server[i+1:]
	}
	if comma := strings.LastIndex(server, ","); comma >= 0 {
		port = strings.TrimSpace(server[comma+1:])
		server = server[:comma]
	}
	if backslash := strings.Index(server, `\`); backslash >= 0 {
		instance = strings.TrimSpace(server[backslash+1:])
		server = server[:backslash]
	}
	return strings.TrimSpace(server), instance, port
}

// SplitPGServer разбирает адрес PostgreSQL так, как его пишет 1С: `host`,
// `host port=5433` (форма из документации платформы) или `host:5433`.
func SplitPGServer(server string) (host, port string) {
	server = strings.TrimSpace(server)
	if i := strings.Index(strings.ToLower(server), "port="); i >= 0 {
		host = strings.TrimSpace(server[:i])
		port = strings.TrimSpace(server[i+len("port="):])
		if end := strings.IndexAny(port, " ;"); end >= 0 {
			port = port[:end]
		}
		return host, port
	}
	if colon := strings.LastIndex(server, ":"); colon > 0 && !strings.Contains(server[colon+1:], `\`) {
		return strings.TrimSpace(server[:colon]), strings.TrimSpace(server[colon+1:])
	}
	return server, ""
}

// IsLoopbackHost — адрес, означающий «эта же машина» с точки зрения того, кто
// его записал. `.` и `(local)` — так 1С пишет локальный SQL Server.
func IsLoopbackHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case ".", "localhost", "(local)", "127.0.0.1", "::1", "":
		return true
	}
	return false
}

// WithHost подставляет другой хост в адрес СУБД, сохраняя экземпляр и порт:
// `host\instance,port` (MSSQL) → `newhost\instance,port`, `host port=5433`
// (PostgreSQL) → `newhost port=5433`.
//
// Нужен там, где адрес локален для того, кто его записал: `.` / `localhost` в
// реестре кластера означают хост сервера 1С, а не машину Архикона (мастер §15).
func WithHost(server, host string) string {
	if i := strings.Index(strings.ToLower(server), "port="); i >= 0 {
		port := strings.TrimSpace(server[i+len("port="):])
		if end := strings.IndexAny(port, " ;"); end >= 0 {
			port = port[:end]
		}
		if port == "" {
			return host
		}
		return host + " port=" + port
	}
	_, instance, port := SplitDBServer(server)
	out := host
	if instance != "" {
		out += `\` + instance
	}
	if port != "" {
		out += "," + port
	}
	return out
}

// FileConnect собирает строку подключения файловой базы так, как её пишет сама
// платформа: `File="D:\bases\buh";`. Обратные слэши не экранируются — это не
// строковый литерал Go.
func FileConnect(dir string) string {
	return `File="` + strings.ReplaceAll(dir, `"`, `""`) + `";`
}
