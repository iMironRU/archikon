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
	info.TableCount = len(tables)
	// «Обновление не завершено» — это не про конфигурацию, а про её запись:
	// проверяем отдельно от чтения CONFIG, чтобы признак был и тогда, когда имя
	// конфигурации прочитать не удалось.
	info.UpdateIncomplete = r.configSavePending(tables)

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
		info.Modified, info.UpdateIncomplete = modified, incomplete
		info.Err = ""
		return info, nil
	}
	if info.Err == "" {
		info.Err = fmt.Sprintf("%v: таблица CONFIG не найдена среди %d таблиц", ErrStructure, len(tables))
	}
	return info, nil
}
