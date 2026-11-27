//go:build windows

package api

import (
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/windows/registry"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
)

// firewallRuleName — имя правила Windows. Одно на продукт: пересоздаём целиком,
// чтобы «разрешить этому адресу» не превращалось в набор старых правил.
const firewallRuleName = "Archikon panel"

// applyFirewall приводит правило файрвола в соответствие с настройкой.
//
// Порт открываем только для разрешённых адресов: пустой список означает «любой»
// — так настраивают в большой сети, и там границу держит сам оператор.
func applyFirewall(ra RemoteAccess) error {
	// Старое правило убираем всегда: и при выключении, и перед пересозданием.
	_ = runNetsh("advfirewall", "firewall", "delete", "rule", "name="+firewallRuleName)
	if !ra.Enabled {
		return nil
	}
	remote := "any"
	if len(ra.Allow) > 0 {
		remote = strings.Join(ra.Allow, ",")
	}
	return runNetsh("advfirewall", "firewall", "add", "rule",
		"name="+firewallRuleName,
		"dir=in", "action=allow", "protocol=TCP", "localport=8787",
		"remoteip="+remote, "profile=any")
}

func runNetsh(args ...string) error {
	out, err := exec.Command("netsh", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("netsh %s: %v (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// rebindListen — перевести службу на другой адрес прослушивания (v1.48).
//
// Адрес задан в командной строке службы, поэтому на ходу его не поменять: правим
// ImagePath в реестре и перезапускаем отдельным процессом — ответ на запрос
// должен дойти до браузера раньше, чем служба остановится.
//
// sc.exe не используем: он пишет подписи на языке системы, и разбор его вывода
// на русской Windows не находит BINARY_PATH_NAME вовсе. Реестр языка не знает.
func rebindListen(serviceName, addr string) error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Services\`+serviceName, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("открыть ключ службы %s: %w", serviceName, err)
	}
	defer key.Close()

	path, _, err := key.GetStringValue("ImagePath")
	if err != nil || strings.TrimSpace(path) == "" {
		return fmt.Errorf("прочитать ImagePath службы %s: %v", serviceName, err)
	}
	// -listen уже есть (ставил установщик): заменяем значение. Нет — добавляем.
	re := regexp.MustCompile(`-listen\s+\S+`)
	if re.MatchString(path) {
		path = re.ReplaceAllString(path, "-listen "+addr)
	} else {
		path = strings.TrimSpace(path) + " -listen " + addr
	}
	// REG_EXPAND_SZ: в пути бывают %ProgramFiles% — тип надо сохранить.
	if err := key.SetExpandStringValue("ImagePath", path); err != nil {
		return fmt.Errorf("записать ImagePath службы %s: %w", serviceName, err)
	}
	// Перезапуск нельзя запускать дочерним процессом службы: SCM убивает всё её
	// дерево при остановке, и команда «start» до неё не доживает (проверено:
	// ImagePath поменялся, служба осталась Stopped). Планировщик заданий живёт
	// отдельно и доводит дело до конца.
	const taskName = "ArchikonRestart"
	action := "cmd /c timeout /t 3 >nul & sc.exe stop " + serviceName +
		" >nul & timeout /t 3 >nul & sc.exe start " + serviceName +
		" & schtasks /delete /tn " + taskName + " /f"
	if out, err := exec.Command("schtasks", "/create", "/tn", taskName, "/tr", action,
		"/sc", "once", "/st", "00:00", "/ru", "SYSTEM", "/f").CombinedOutput(); err != nil {
		return fmt.Errorf("создать задание перезапуска: %v (%s)", err, strings.TrimSpace(decodeOEM(out)))
	}
	if out, err := exec.Command("schtasks", "/run", "/tn", taskName).CombinedOutput(); err != nil {
		return fmt.Errorf("запустить задание перезапуска: %v (%s)", err, strings.TrimSpace(decodeOEM(out)))
	}
	return nil
}

func hideWindow() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true}
}

// decodeOEM — вывод консольных программ в кодировке системы: без этого ошибка
// в журнале выглядит кракозябрами.
func decodeOEM(raw []byte) string {
	text := strings.ReplaceAll(string(raw), "\x00", "")
	for _, enc := range []encoding.Encoding{charmap.CodePage866, charmap.Windows1251} {
		if decoded, err := enc.NewDecoder().String(text); err == nil && utf8.ValidString(decoded) {
			return decoded
		}
	}
	return text
}
