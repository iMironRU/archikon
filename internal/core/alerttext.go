package core

import (
	"fmt"
	"math"
	"path"
	"strings"

	"github.com/archikon/archikon/pkg/sdk"
)

// Тексты алертов для каналов уведомлений (v1.26). Формулировки — те же, что
// на экране «Алерты» (webui/static/js: alertTitle, alertText): что видно в
// интерфейсе, то и уходит в канал (мастер §11.6). Кодов и JSON не показываем.

// Тип проверочного сообщения канала — не алерт.
const AlertTypeTest = "TEST"

var alertTitles = map[string]string{
	AlertBackupFailed:            "Задача бэкапа упала",
	AlertNoBackupForDays:         "База давно не копировалась",
	AlertPreflightRefused:        "Копию не начали: проверка перед копией не прошла",
	AlertVerifyRegression:        "Копия перестала быть восстановимой",
	AlertIntegrityFailed:         "Файл копии побился или пропал",
	"COPY_DETECTED":              "Найдена копия защищаемых данных",
	AlertOverwriteDetected:       "На месте базы оказалась чужая",
	AlertForkCreated:             "Появилась копия данных",
	AlertDestructiveRestore:      "База затёрта восстановлением",
	"COORDINATE_DRIFT":           "База переехала",
	"COORDINATE_CHANGED":         "У базы новый адрес",
	AlertSelfBackupFailed:        "Самобэкап не отработал",
	AlertLowSpace:                "Мало места в хранилище",
	AlertSourceNotReady:          "Копию снять не получится",
	AlertStorageUnreachable:      "Хранилище недоступно",
	AlertSelfBackupNotConfigured: "Самобэкап не настроен",
	AlertScanSourceFailed:        "Сканер не видит источник баз",
	AlertScanNewBase:             "Новая база, ещё не под защитой",
	AlertRotationDone:            "Ротация отработала",
	AlertRotationDeleteFailed:    "Ротация не смогла удалить копии",
	AlertTypeTest:                "Проверка канала уведомлений",
}

// AlertTitle — заголовок алерта словами.
func AlertTitle(alertType string) string {
	if t, ok := alertTitles[alertType]; ok {
		return t
	}
	return alertType
}

// AlertBody — что случилось, из данных алерта.
func AlertBody(alertType string, payload map[string]any) string {
	str := func(k string) string {
		v, ok := payload[k]
		if !ok || v == nil {
			return ""
		}
		return strings.TrimSpace(fmt.Sprint(v))
	}
	num := func(k string) (float64, bool) {
		switch v := payload[k].(type) {
		case float64:
			return v, true
		case int64:
			return float64(v), true
		case int:
			return float64(v), true
		}
		return 0, false
	}
	reason := str("reason")
	if reason == "" {
		reason = str("причина")
	}
	or := func(a, b string) string {
		if a != "" {
			return a
		}
		return b
	}

	// Сводный алерт (v1.37): одна причина на много баз. Список — в тексте, но
	// коротко: у Telegram и MAX есть лимит, а «и ещё 24» читается лучше обрыва.
	grouped := func(prefix string) string {
		bases := baseList(payload["bases"])
		if len(bases) <= 1 {
			return ""
		}
		shown := bases
		tail := ""
		if len(shown) > 5 {
			shown, tail = shown[:5], fmt.Sprintf(" и ещё %d", len(bases)-5)
		}
		return fmt.Sprintf("%s%s — баз: %d (%s%s)", prefix, reason, len(bases), strings.Join(shown, ", "), tail)
	}

	switch alertType {
	case AlertBackupFailed:
		if g := grouped("Копия не снялась: "); g != "" {
			return g
		}
		if reason != "" {
			return "Копия не снялась: " + reason
		}
	case AlertPreflightRefused:
		if g := grouped("Копию не начинали: "); g != "" {
			return g
		}
		if reason != "" {
			return "Копию не начинали: " + reason
		}
	case AlertNoBackupForDays:
		if v, ok := payload["была_ли_копия"].(bool); ok && !v {
			return "Копий этой базы ещё не было, хотя она под защитой."
		}
		return "Копии по расписанию не появляются."
	case AlertLowSpace:
		free, ok1 := num("свободно")
		total, ok2 := num("всего")
		if ok1 && ok2 && total > 0 {
			return fmt.Sprintf("Свободно %s из %s — меньше %s %%.", humanBytes(free), humanBytes(total), str("порог_процент"))
		}
	case AlertIntegrityFailed, AlertVerifyRegression:
		var parts []string
		if k := str("ключ"); k != "" {
			parts = append(parts, "Копия "+path.Base(k)+".")
		}
		if reason != "" {
			parts = append(parts, reason)
		}
		return strings.Join(parts, " ")
	case AlertSelfBackupFailed:
		if reason != "" {
			return reason + ". Без самобэкапа после потери сервера восстанавливать нечего."
		}
		return "Без самобэкапа после потери сервера восстанавливать нечего."
	case AlertSourceNotReady:
		var reasons []string
		if list, ok := payload["reasons"].([]any); ok {
			for _, r := range list {
				reasons = append(reasons, fmt.Sprint(r))
			}
		}
		text := or(strings.Join(reasons, "; "), "Проверка перед копией не прошла.")
		if !strings.HasSuffix(text, ".") {
			text += "."
		}
		return text + " Ночная копия упадёт, если не починить."
	case AlertStorageUnreachable:
		prefix := ""
		if s := str("хранилище"); s != "" {
			prefix = s + ": "
		}
		return prefix + or(reason, "нет доступа") + ". Копиям некуда ложиться."
	case AlertSelfBackupNotConfigured:
		return "После потери сервера восстановить Архикон будет не из чего: ни политик, ни ключей, ни списка копий."
	case AlertScanSourceFailed:
		prefix := ""
		if p := str("provider"); p != "" {
			prefix = "Источник «" + p + "»: "
		}
		return prefix + or(reason, "не читается") + ". Новые и пропавшие базы там не будут замечены."
	case AlertScanNewBase:
		if name := str("база"); name != "" {
			return "Сканер нашёл новую базу «" + name + "», ещё не под защитой."
		}
		return "Сканер нашёл новую базу — возьмите её под защиту."
	case "COPY_DETECTED":
		return "Похожа на копию защищаемой базы: копия персональных данных оказалась в новом месте. Нужен ответ — самостоятельная это база или копия."
	case AlertForkCreated:
		if c := str("координата"); c != "" {
			return "Восстановлением появилась копия данных в " + c + "."
		}
		return "Восстановлением появилась копия данных."
	case AlertDestructiveRestore:
		s := "Копию восстановили поверх базы"
		if c := str("координата"); c != "" {
			s += " в " + c
		}
		if who := str("инициатор"); who != "" {
			s += "; инициатор — " + who
		}
		return s + "."
	case AlertOverwriteDetected:
		return or(str("что_произошло"), str("что_проверить"))
	case "COORDINATE_DRIFT":
		if old := str("старая"); old != "" {
			return old + " → " + str("новая")
		}
	case AlertRotationDone:
		removed, _ := num("удалено")
		freed, _ := num("освобождено")
		s := fmt.Sprintf("Удалено копий с истёкшим сроком: %.0f, освобождено %s.", removed, humanBytes(freed))
		if list, ok := payload["базы"].([]any); ok && len(list) > 0 {
			names := make([]string, len(list))
			for i, v := range list {
				names[i] = fmt.Sprint(v)
			}
			s += " Базы: " + strings.Join(names, ", ")
			if total, ok := num("баз"); ok && int(total) > len(names) {
				s += fmt.Sprintf(" и ещё %d", int(total)-len(names))
			}
			s += "."
		}
		return s
	case AlertRotationDeleteFailed:
		n, _ := num("не_удалено")
		s := fmt.Sprintf("Не удалось удалить файлов копий: %.0f — место не освобождается.", n)
		if h := str("хранилище"); h != "" {
			s = h + ": " + s
		}
		if reason != "" {
			s += " " + reason
		}
		return s
	case "COORDINATE_CHANGED":
		if c := str("координата"); c != "" {
			return "Новый адрес: " + c
		}
	}
	return reason
}

// classWords и severityWords — как на экране.
var (
	classWords    = map[string]string{sdk.ClassOperational: "операционный", sdk.ClassGovernance: "governance", sdk.ClassInfo: "инфо"}
	severityWords = map[string]string{sdk.SeverityHigh: "важно", sdk.SeverityMedium: "внимание", sdk.SeverityLow: "к сведению"}
)

// ClassWord и SeverityWord — класс и важность словами.
func ClassWord(class string) string {
	if w, ok := classWords[class]; ok {
		return w
	}
	return class
}

func SeverityWord(severity string) string {
	if w, ok := severityWords[severity]; ok {
		return w
	}
	return severity
}

// humanBytes — размер как на экране: «1,3 ГБ».
func humanBytes(b float64) string {
	units := []string{"Б", "КБ", "МБ", "ГБ", "ТБ"}
	i := 0
	for b >= 1024 && i < len(units)-1 {
		b /= 1024
		i++
	}
	s := fmt.Sprintf("%.1f", b)
	if i == 0 || b >= 100 || math.Mod(b, 1) == 0 {
		s = fmt.Sprintf("%.0f", b)
	}
	return strings.Replace(s, ".", ",", 1) + " " + units[i]
}
