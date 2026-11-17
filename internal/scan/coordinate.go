package scan

import (
	"fmt"
	"strings"

	"github.com/archikon/archikon/internal/onec"
)

// NormalizeSQL приводит координату клиент-серверной базы к сравнимому виду.
//
// Инв. 11: координаты сравниваются в нормализованной форме. Регистр имени
// сервера и порт по умолчанию не должны превращать одну базу в две.
//
// `.`, `localhost`, `(local)` локальны для хоста сервера 1С и из сегмента
// Архикона означают другое место. В координате они остаются как есть — это
// идентичность базы, и переименовывать её на живой установке нельзя; адрес для
// подключения разрешается отдельно, по хосту реестра (v1.31, мастер §15).
func NormalizeSQL(server, database string) string {
	host, instance, port := onec.SplitDBServer(server)

	host = strings.ToLower(strings.TrimSpace(host))
	if onec.IsLoopbackHost(host) {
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

// NormalizePG — координата базы на PostgreSQL: `host:port/база`, порт по
// умолчанию 5432. Адрес 1С пишет по-своему (`host port=5433`) — разбор в onec.
func NormalizePG(server, database string) string {
	host, port := onec.SplitPGServer(server)
	host = strings.ToLower(strings.TrimSpace(host))
	if onec.IsLoopbackHost(host) {
		host = "localhost"
	}
	if port == "" {
		port = "5432"
	}
	// Имя базы в PostgreSQL регистрозависимо — не приводим.
	return fmt.Sprintf("%s:%s/%s", host, port, strings.TrimSpace(database))
}

// NormalizeDB — координата клиент-серверной базы по движку: у MSSQL и
// PostgreSQL разные форматы адреса и порты по умолчанию (инв. 11).
func NormalizeDB(engine, server, database string) string {
	if engine == EnginePostgreSQL {
		return NormalizePG(server, database)
	}
	return NormalizeSQL(server, database)
}

// IsAmbiguousHost — адрес осмыслен только на хосте сервера 1С.
// Такую координату нельзя использовать для подключения из другого сегмента,
// и оператору об этом надо сказать, а не подставлять что-то наугад.
func IsAmbiguousHost(server string) bool {
	host, _, _ := onec.SplitDBServer(server)
	return onec.IsLoopbackHost(host)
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
