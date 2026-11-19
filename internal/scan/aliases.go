package scan

import "strings"

// Формы одной и той же файловой базы (v1.41).
//
// Координата — идентичность источника (инв. 1), и переписывать её на живой
// установке нельзя. Но одну и ту же базу можно увидеть по-разному: `D:\Bases\БП`
// и `\\server\share\Bases\БП` — это одно место, если D: это сетевой диск.
// Отсюда правило: координата остаётся как её увидели, а привязка запоминается
// для ВСЕХ известных форм. Тогда переподключение диска другой буквой или через
// UNC не создаёт новый источник и не оставляет зомби-LOST.

// pathAliases — другие формы той же координаты. Пусто, если других форм нет
// или платформа не умеет их получить (тогда честно ничего не выдумываем).
func pathAliases(normalized string) []string {
	if normalized == "" {
		return nil
	}
	// Локальный путь с буквой диска: буква может оказаться сетевым диском,
	// а имя каталога — коротким (8.3) там, где его можно развернуть.
	if isDrivePath(normalized) {
		var out []string
		if unc, ok := driveToUNC(normalized); ok && unc != normalized {
			out = append(out, unc)
		}
		if long, ok := longPathAlias(normalized); ok && long != normalized {
			out = append(out, long)
		}
		return out
	}
	// UNC: обратное соответствие даёт только перечисление подключённых дисков.
	if strings.HasPrefix(normalized, "//") {
		if drive, ok := uncToDrive(normalized); ok && drive != normalized {
			return []string{drive}
		}
	}
	return nil
}

// isDrivePath — `c:/...`, а не `//server/...` и не `/unix/path`.
func isDrivePath(p string) bool {
	if len(p) < 3 || p[0] < 'a' || p[0] > 'z' || p[1] != ':' || p[2] != '/' {
		return false
	}
	// `c://server/share` — это UNC, записанный с «диском»-заглушкой.
	return !strings.HasPrefix(p[2:], "//")
}

// splitDrive — `c:/base1c/колос` → `c:`, `/base1c/колос`.
func splitDrive(p string) (string, string) {
	if !isDrivePath(p) {
		return "", p
	}
	return p[:2], p[2:]
}
