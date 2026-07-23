package scan

import (
	"fmt"
	"strings"
)

// NormalizeSQL приводит координату клиент-серверной базы к сравнимому виду.
//
// Инв. 11: координаты сравниваются в нормализованной форме. Регистр имени
// сервера и порт по умолчанию не должны превращать одну базу в две.
//
// TODO(открытый вопрос, мастер §15): таблица алиасов СУБД. `.`, `localhost`,
// `(local)` локальны для хоста сервера 1С и из сегмента Архикона означают
// другое место. Помечаем их явно, а не молча считаем адресом.
func NormalizeSQL(server, database string) string {
	host, instance, port := splitSQLServer(server)

	host = strings.ToLower(strings.TrimSpace(host))
	if isLoopback(host) {
		// Сохраняем как есть: подменять на имя хоста нельзя — мы не знаем,
		// с чьей точки зрения эта «локальность» записана.
		host = "localhost"
	}
	if port == "" {
		port = "1433"
	}

	coordinate := host
	if instance != "" {
		coordinate += "\\" + strings.ToLower(instance)
	}
	return fmt.Sprintf("%s:%s/%s", coordinate, port, strings.ToLower(strings.TrimSpace(database)))
}

// IsAmbiguousHost — адрес осмыслен только на хосте сервера 1С.
// Такую координату нельзя использовать для подключения из другого сегмента,
// и оператору об этом надо сказать, а не подставлять что-то наугад.
func IsAmbiguousHost(server string) bool {
	host, _, _ := splitSQLServer(server)
	return isLoopback(strings.ToLower(strings.TrimSpace(host)))
}

func isLoopback(host string) bool {
	switch host {
	case ".", "localhost", "(local)", "127.0.0.1", "::1", "":
		return true
	}
	return false
}

// splitSQLServer разбирает `host\instance,port` — так адрес пишет сама 1С.
func splitSQLServer(server string) (host, instance, port string) {
	server = strings.TrimSpace(server)

	if comma := strings.LastIndex(server, ","); comma >= 0 {
		port = strings.TrimSpace(server[comma+1:])
		server = server[:comma]
	}
	if backslash := strings.Index(server, "\\"); backslash >= 0 {
		instance = strings.TrimSpace(server[backslash+1:])
		server = server[:backslash]
	}
	return strings.TrimSpace(server), instance, port
}

// NormalizePath приводит путь к файловой базе к сравнимому виду.
//
// Локальный путь и UNC одной базы — не две базы, а одна в разных формах
// (§6.3). Свести их окончательно можно только зная маппинг дисков и шар,
// поэтому здесь — то, что делается достоверно: разделители, регистр,
// хвостовой слэш.
//
// TODO(открытый вопрос, мастер §15): канон UNC → UUID тома/шары.
func NormalizePath(path string) (normalized, form string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", FormLocalPath
	}

	unified := strings.ReplaceAll(path, "\\", "/")
	unified = strings.TrimRight(unified, "/")

	// Регистр: Windows регистронезависима, и `D:\Bases` с `d:\bases` — одно
	// место. На Linux это не так, но пути к базам 1С там приходят от той же
	// платформы, что и на Windows.
	unified = strings.ToLower(unified)

	if strings.HasPrefix(unified, "//") {
		return "//" + strings.TrimLeft(unified, "/"), FormUNC
	}
	return unified, FormLocalPath
}
