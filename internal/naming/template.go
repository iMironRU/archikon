// Package naming строит ключи артефактов: машинный префикс + человеческое имя.
//
// Основание: archikon-naming.md, design-doc §2.
//
// Главное правило: имя — ярлык для человека, а не источник правды (инв. 1).
// Ротацией рулит каталог, восстановление выбирает точку из каталога, родословную
// несёт meta.yml. Парсить имя обратно ради логики ЗАПРЕЩЕНО: если понадобилось —
// значит, чего-то не хватает в каталоге или meta.yml, и чинить надо там.
package naming

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Пресеты шаблонов (naming §3).
const (
	PresetReadable = "{base}_{date}_{time}_{short}"
	PresetVerbose  = "{host}_{base}_{engine}_{date}_{time}_{short}"
	PresetMachine  = "{point_id}"
)

// DefaultTemplate — читаемый пресет, дефолт политики.
const DefaultTemplate = PresetReadable

// ShortHashLen — длина {short}: префикс point_id, гарантирующий уникальность
// в пределах источника.
const ShortHashLen = 8

// Расширения артефакта и его спутника. meta.yml пишется ПОСЛЕДНИМ — это маркер
// завершённости точки (инв. 4).
const (
	ArtifactExt = ".bin"
	MetaExt     = ".meta.yml"
)

// SelfPrefix — зарезервированный префикс самобэкапа: шаблон оператора к нему
// не применяется, имя должно читаться без работающего Архикона.
const SelfPrefix = "__archikon_self__/"

// SourcesPrefix — машинная часть ключа: стабильна, переживает переименование
// базы, даёт эффективный list(префикс) при DR.
const SourcesPrefix = "sources/"

// SourceDir — каталог артефактов базы в хранилище: всё, что ядро пишет о ней,
// лежит под ним.
func SourceDir(nativeID string) string { return SourcesPrefix + nativeID + "/" }

// Ошибки валидации шаблона.
var (
	ErrEmptyTemplate = errors.New("шаблон именования пуст")
	ErrNotUnique     = errors.New("шаблон обязан содержать {short} или {point_id}: без них уникальность не гарантирована")
)

// UnknownTokenError — в шаблоне встретился неизвестный токен.
type UnknownTokenError struct{ Token string }

func (e *UnknownTokenError) Error() string {
	return fmt.Sprintf("неизвестный токен %s (известные: %s)", e.Token, strings.Join(KnownTokens(), ", "))
}

// Fields — значения токенов на момент снятия копии. Всё, что здесь лежит, —
// снимок: host и base могут дрейфовать, имя остаётся со старым значением.
type Fields struct {
	Base     string // имя базы, до санитизации
	Host     string // хост координаты на момент снятия
	Engine   string // mssql | pg | file
	Class    string // physical | logical | snapshot
	Policy   string // имя политики
	NativeID string // GUID источника
	PointID  string // GUID точки
	Seq      int    // порядковый в пределах слота
	At       time.Time
	// Translit включает транслитерацию кириллицы в {base}/{host}.
	Translit bool
}

type tokenFunc func(Fields) string

var tokens = map[string]tokenFunc{
	"{base}":      func(f Fields) string { return Sanitize(f.Base, f.Translit) },
	"{host}":      func(f Fields) string { return Sanitize(f.Host, f.Translit) },
	"{engine}":    func(f Fields) string { return Sanitize(f.Engine, f.Translit) },
	"{class}":     func(f Fields) string { return Sanitize(f.Class, f.Translit) },
	"{date}":      func(f Fields) string { return f.At.Format("20060102") },
	"{time}":      func(f Fields) string { return f.At.Format("1504") },
	"{policy}":    func(f Fields) string { return Sanitize(f.Policy, f.Translit) },
	"{seq}":       func(f Fields) string { return fmt.Sprintf("%02d", f.Seq) },
	"{short}":     func(f Fields) string { return Short(f.PointID) },
	"{native_id}": func(f Fields) string { return f.NativeID },
	"{point_id}":  func(f Fields) string { return f.PointID },
}

// KnownTokens возвращает отсортированный список поддерживаемых токенов.
func KnownTokens() []string {
	out := make([]string, 0, len(tokens))
	for t := range tokens {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// Short — короткий хеш точки: первые ShortHashLen символов point_id без дефисов.
func Short(pointID string) string {
	s := strings.ReplaceAll(pointID, "-", "")
	if len(s) > ShortHashLen {
		s = s[:ShortHashLen]
	}
	return s
}

// ValidateTemplate проверяет шаблон при настройке политики: неизвестный токен —
// отказ; отсутствие {short}/{point_id} — отказ (naming §4, §8).
func ValidateTemplate(tmpl string) error {
	if strings.TrimSpace(tmpl) == "" {
		return ErrEmptyTemplate
	}
	for _, tok := range extractTokens(tmpl) {
		if _, ok := tokens[tok]; !ok {
			return &UnknownTokenError{Token: tok}
		}
	}
	if !strings.Contains(tmpl, "{short}") && !strings.Contains(tmpl, "{point_id}") {
		return ErrNotUnique
	}
	return nil
}

// extractTokens вытаскивает все {…} из шаблона, включая незакрытые/пустые —
// они не совпадут ни с одним известным и дадут внятный отказ.
func extractTokens(tmpl string) []string {
	var out []string
	rest := tmpl
	for {
		open := strings.Index(rest, "{")
		if open < 0 {
			return out
		}
		close := strings.Index(rest[open:], "}")
		if close < 0 {
			return append(out, rest[open:])
		}
		out = append(out, rest[open:open+close+1])
		rest = rest[open+close+1:]
	}
}

// RenderName разворачивает шаблон в имя файла (без расширения).
// Шаблон предварительно валидируется — рендер невалидного шаблона отказывает.
func RenderName(tmpl string, f Fields) (string, error) {
	if err := ValidateTemplate(tmpl); err != nil {
		return "", err
	}
	out := tmpl
	for tok, fn := range tokens {
		if strings.Contains(out, tok) {
			out = strings.ReplaceAll(out, tok, fn(f))
		}
	}
	out = collapseUnderscores(out)
	out = strings.Trim(out, "_.")
	if out == "" {
		return "", fmt.Errorf("шаблон %q развернулся в пустое имя", tmpl)
	}
	return out, nil
}

// ArtifactKey — полный ключ артефакта: машинный префикс + человеческое имя.
// Для плагина ключ непрозрачен; иерархию строит ядро (§9.1 мастера).
func ArtifactKey(tmpl string, f Fields) (string, error) {
	name, err := RenderName(tmpl, f)
	if err != nil {
		return "", err
	}
	prefix := SourceDir(f.NativeID)
	key := prefix + name + ArtifactExt
	if len(key) > MaxKeyLen {
		// Режем только человеческую часть: префикс и расширение неприкосновенны,
		// по ним ядро делает list при DR.
		budget := MaxKeyLen - len(prefix) - len(ArtifactExt)
		if budget <= 0 {
			return "", fmt.Errorf("префикс ключа длиннее лимита %d", MaxKeyLen)
		}
		name = strings.Trim(truncateRunes(name, budget), "_.")
		key = prefix + name + ArtifactExt
	}
	return key, nil
}

// MetaKey — ключ спутника: то же имя, другое расширение.
func MetaKey(artifactKey string) string {
	return strings.TrimSuffix(artifactKey, ArtifactExt) + MetaExt
}

// AttemptKey — ключ повторной попытки на immutable-назначении (naming §4.1).
// Техническая метка ядра: в шаблон оператора не входит. Возникает только когда
// докачка невозможна, а delete запрещён WORM'ом.
func AttemptKey(artifactKey string, attempt int) string {
	base := strings.TrimSuffix(artifactKey, ArtifactExt)
	return fmt.Sprintf("%s-attempt-%d%s", base, attempt, ArtifactExt)
}

// SelfBackupKey — ключ самобэкапа. Никаких токенов: имя должно читаться
// человеком без работающего Архикона, в этом весь смысл (naming §7).
func SelfBackupKey(at time.Time) string {
	return SelfPrefix + at.UTC().Format("20060102T150405Z") + ".selfbackup"
}
