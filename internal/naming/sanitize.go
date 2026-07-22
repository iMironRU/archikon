package naming

import (
	"strings"
	"unicode"
)

// MaxComponentLen — предел на подставляемое значение {base}/{host} (naming §5).
const MaxComponentLen = 40

// MaxKeyLen — предел на полный ключ артефакта: запас под лимит S3 (1024)
// и Windows MAX_PATH (260).
const MaxKeyLen = 200

// Транслитерация кириллицы. Опция, по умолчанию включена для FTP/SFTP, где
// кодировка сервера непредсказуема (CP1251 vs UTF-8 → кракозябры).
var translitTable = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e",
	'ж': "zh", 'з': "z", 'и': "i", 'й': "y", 'к': "k", 'л': "l", 'м': "m",
	'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u",
	'ф': "f", 'х': "h", 'ц': "c", 'ч': "ch", 'ш': "sh", 'щ': "sch",
	'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
}

// forbidden — символы, запрещённые в именах файлов Windows, плюс те, что
// шумят в URL, шелле и логах. Фигурные скобки — чтобы развёрнутое имя нельзя
// было спутать с неразвёрнутым токеном шаблона.
const forbidden = `<>:"/\|?*()[]{}'` + "`" + `,;&$%#!@~^+=`

// Sanitize приводит человеческое значение ({base}, {host}) к безопасному виду.
// Настоящее имя базы при этом не страдает: правда живёт в meta.yml и каталоге,
// санитизация калечит только ярлык (naming §5).
func Sanitize(s string, translit bool) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case translit && isCyrillic(r):
			b.WriteString(transliterate(r))
		case r < 0x20 || r == 0x7f:
			b.WriteByte('_')
		case unicode.IsSpace(r) || strings.ContainsRune(forbidden, r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}

	out := collapseUnderscores(b.String())
	out = strings.Trim(out, "_.")
	out = truncateRunes(out, MaxComponentLen)
	return strings.Trim(out, "_.")
}

func isCyrillic(r rune) bool {
	lower := unicode.ToLower(r)
	_, ok := translitTable[lower]
	return ok
}

func transliterate(r rune) string {
	lower := unicode.ToLower(r)
	repl, ok := translitTable[lower]
	if !ok {
		return string(r)
	}
	if r == lower || repl == "" {
		return repl
	}
	// Заглавную кириллицу отдаём с заглавной латинской: Бухгалтерия → Buhgalteriya.
	return strings.ToUpper(repl[:1]) + repl[1:]
}

func collapseUnderscores(s string) string {
	var b strings.Builder
	prevUnderscore := false
	for _, r := range s {
		if r == '_' {
			if prevUnderscore {
				continue
			}
			prevUnderscore = true
		} else {
			prevUnderscore = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}
