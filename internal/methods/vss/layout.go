package vss

import (
	"path"
	"strings"
)

// DatabaseFile — файл базы. Без него артефакт не копия базы.
const DatabaseFile = "1Cv8.1CD"

// Состав копии файловой базы.
//
// Каталог файловой базы — это не только 1Cv8.1CD. Рядом живут журнал
// регистрации, состояние регламентных заданий, наша метка-файл — и то, что
// платформа пересоздаёт сама: блокировки, временные файлы, индексы.
//
// Правило — «берём всё, кроме заведомо пересоздаваемого». Обратное правило
// («только перечисленное») теряло бы то, о чём мы не знаем, а потеря данных
// в копии хуже лишних мегабайт.
//
// Исключение особого рода — DoNotCopy.txt. Его кладёт БСП, и в нём прямо
// написано: при копировании файлов базы, в том числе при создании резервной
// копии, этот файл не копировать. По нему прикладное решение узнаёт, что база
// скопирована, и спрашивает, разрешена ли работа с внешними ресурсами. Взять
// его в копию — значит позволить восстановленному экземпляру слать почту и
// синхронизироваться от имени оригинала.
var (
	excludedNames = map[string]bool{
		"donotcopy.txt": true, // маркер копирования БСП, см. выше
		"1cv8tmp.1cd":   true, // временная база сеанса
		"1cv8.cgr":      true, // блокировка
	}
	excludedDirs = map[string]bool{
		"1cv8temp":    true, // временный каталог
		"1chelpindex": true, // индекс справки, перестраивается
	}
	excludedExts = map[string]bool{
		".cfl": true, // пустые файлы-флаги блокировок
		".1cl": true, // блокировки 1Cv8.1CL, 1Cv8snc.1CL…
		".lck": true, // блокировка планировщика заданий
	}
)

// included решает, войдёт ли путь в копию. rel — путь относительно каталога
// базы, через «/».
func included(rel string, isDir bool) bool {
	name := strings.ToLower(path.Base(rel))
	if isDir {
		if excludedDirs[name] {
			return false
		}
		// Индекс полнотекстового поиска (1Cv8FTxt, 1Cv8FTxt2): перестраивается
		// платформой и бывает размером с саму базу.
		return !strings.HasPrefix(name, "1cv8ftxt")
	}
	if excludedNames[name] || excludedExts[path.Ext(name)] {
		return false
	}
	return true
}

// isDatabaseFile — главный файл базы в корне каталога.
func isDatabaseFile(rel string) bool {
	return strings.EqualFold(rel, DatabaseFile)
}
