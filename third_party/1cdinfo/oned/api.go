package oned

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

// reAnyGUID — любой GUID в тексте.
var reAnyGUID = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// reTableName — имя таблицы в описании: оно идёт первым, в кавычках.
var reTableName = regexp.MustCompile(`^\s*\{\s*"([^"]+)"`)

// tableName вытаскивает имя таблицы из описания.
func tableName(text string) string {
	if m := reTableName.FindStringSubmatch(text); m != nil {
		return strings.ToUpper(m[1])
	}
	return ""
}

// Read открывает файловую базу и возвращает то, что нужно знать о ней.
//
// Ошибка возвращается только если база не открылась как база 1С или формат не
// наш. «Конфигурацию достать не удалось» — это поле Err в Info, а не отказ:
// оператору всё равно полезно знать, что база есть, просто не открывалась
// платформой ни разу (у только что созданной базы корневой записи ещё нет).
func Read(path string) (Info, error) {
	r, err := open(path)
	if err != nil {
		return Info{}, err
	}
	defer r.Close()

	info := Info{FormatVersion: r.format, BlockSize: r.blockSz}
	t0 := time.Now()
	tables, err := r.tableDescriptions()
	if os.Getenv("ARCHIKON_1CDINFO_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "описания таблиц: %v\n", time.Since(t0))
	}
	if err != nil {
		info.Err = err.Error()
		return info, nil
	}
	// Считаем уникальные имена, как info1cd: в списке описаний одна и та же
	// таблица встречается дважды (разные версии описания), и «1314» вместо
	// «1312» — это не число таблиц, а число записей списка.
	info.TableCount = uniqueTableCount(tables)
	// «Обновление не завершено» сообщаем только для базы, конфигурацию которой
	// удалось прочитать: на базе, где разбор не сложился, запись про CONFIGSAVE
	// тоже может быть прочитана неверно, а пугать оператора догадкой нельзя.
	// Эталон (info1cd) на таких базах печатает Error parsing и про признак молчит.
	pendingUpdate := r.configSavePending(tables)

	for _, text := range tables {
		if tableName(text) != "CONFIG" {
			continue
		}
		schema, err := parseTableSchema(text)
		if err != nil {
			info.Err = err.Error()
			continue
		}
		name, version, modified, incomplete, err := r.configFromTable(schema)
		if err != nil {
			info.Err = err.Error()
			continue
		}
		info.ConfigName, info.ConfigVersion = name, version
		info.Modified = modified
		// Признак из CONFIGSAVE — поверх того, что сказала запись CONFIG: имя
		// прочитано, значит и о записи конфигурации можно судить.
		info.UpdateIncomplete = pendingUpdate || incomplete
		info.Err = ""
		return info, nil
	}
	if info.Err == "" {
		info.Err = fmt.Sprintf("%v: таблица CONFIG не найдена среди %d таблиц", ErrStructure, len(tables))
	}
	return info, nil
}

// uniqueTableCount — сколько в базе разных таблиц.
//
// В списке описаний одна и та же таблица встречается дважды (разные версии
// описания), поэтому длина списка — не число таблиц. info1cd считает уникальные
// имена, и мы считаем так же, иначе наши «1314» расходятся с эталонными «1312».
func uniqueTableCount(tables []string) int {
	seen := make(map[string]struct{}, len(tables))
	for _, text := range tables {
		seen[tableName(text)] = struct{}{}
	}
	return len(seen)
}
