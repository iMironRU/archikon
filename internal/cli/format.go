package cli

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Таблицы и человеческие величины: консоль читают глазами, а не парсером.
// Для парсеров есть --json — там ровно то, что отдал API.

// table рисует простую таблицу без рамок: так её можно копировать в письмо.
func table(headers []string, rows [][]string) string {
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = utf8.RuneCountInString(h)
	}
	for _, row := range rows {
		for i, cell := range row {
			if i < len(widths) {
				if n := utf8.RuneCountInString(cell); n > widths[i] {
					widths[i] = n
				}
			}
		}
	}
	var b strings.Builder
	writeRow := func(cells []string) {
		for i, w := range widths {
			cell := ""
			if i < len(cells) {
				cell = cells[i]
			}
			b.WriteString(cell)
			if i < len(widths)-1 {
				b.WriteString(strings.Repeat(" ", w-utf8.RuneCountInString(cell)+2))
			}
		}
		b.WriteString("\n")
	}
	writeRow(headers)
	var sep []string
	for _, w := range widths {
		sep = append(sep, strings.Repeat("─", w))
	}
	writeRow(sep)
	for _, row := range rows {
		writeRow(row)
	}
	return b.String()
}

// humanBytes — размер по-русски и по-человечески: «2.33 ГБ», а не «2332090368».
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d Б", n)
	}
	units := []string{"КБ", "МБ", "ГБ", "ТБ", "ПБ"}
	value := float64(n)
	for _, u := range units {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.2f %s", value, u)
		}
	}
	return fmt.Sprintf("%.1f ЭБ", value)
}

// humanAge — «5 мин назад» вместо ISO-даты: в консоли важнее давность.
func humanAge(t time.Time, now time.Time) string {
	if t.IsZero() {
		return "—"
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "только что"
	case d < time.Hour:
		return fmt.Sprintf("%d мин назад", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d ч назад", int(d.Hours()))
	default:
		return fmt.Sprintf("%d дн назад", int(d.Hours()/24))
	}
}

// parseTime — API отдаёт ISO-8601 в UTC («2026-11-28T08:37:39Z»).
func parseTime(raw string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.Local()
		}
	}
	return time.Time{}
}

// statusWord — состояние источника словами, как в панели.
func statusWord(status string) string {
	switch status {
	case "OK":
		return "готова"
	case "DEGRADED":
		return "с оговорками"
	case "PARKED":
		return "отложена"
	case "SUSPECT":
		return "под сомнением"
	case "MISSING":
		return "пропала"
	case "IGNORED":
		return "исключена"
	case "DISCOVERED":
		return "найдена"
	default:
		return strings.ToLower(status)
	}
}

// taskWord — состояние задачи.
func taskWord(status string) string {
	switch status {
	case "SUCCESS":
		return "успех"
	case "FAILED":
		return "провал"
	case "RUNNING":
		return "идёт"
	case "QUEUED":
		return "в очереди"
	default:
		return strings.ToLower(status)
	}
}

// severityWord — важность алерта.
func severityWord(s string) string {
	switch strings.ToUpper(s) {
	case "HIGH":
		return "важно"
	case "MEDIUM":
		return "средне"
	case "LOW":
		return "к сведению"
	default:
		return strings.ToLower(s)
	}
}

// sortedKeys — стабильный порядок для карт в выводе.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// truncate — обрезать длинный текст по рунам, чтобы таблица не разъезжалась.
func truncate(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return string(runes[:limit-1]) + "…"
}
