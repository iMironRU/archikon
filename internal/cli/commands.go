package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

// Команды консоли. Каждая — один вызов API и человеческий вывод; ни одна не
// решает за демон, что делать с базой.

// State — ответ /state.
type State struct {
	Mode    string `json:"mode"`
	Version string `json:"version"`
}

// Source — база в списке источников.
type Source struct {
	NativeID      string `json:"native_id"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	Engine        string `json:"engine"`
	Role          string `json:"role"`
	Status        string `json:"status"`
	Coordinate    string `json:"coordinate"`
	SizeBytes     int64  `json:"size_bytes"`
	Configuration *struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		// UpdateIncomplete — в базе незавершённое обновление конфигурации:
		// восстанавливать такую копию значит вернуть базу в промежуточное
		// состояние. Приходит только когда признак есть.
		UpdateIncomplete bool `json:"update_incomplete"`
	} `json:"configuration"`
}

// Task — запуск копии.
type Task struct {
	ID         string `json:"id"`
	SourceName string `json:"source_name"`
	Status     string `json:"status"`
	StartedAt  string `json:"started_at"`
	Error      string `json:"error"`
	Progress   *struct {
		Phase   string `json:"phase"`
		Percent int    `json:"percent"`
	} `json:"progress"`
}

// Alert — событие.
//
// Title заполняется перед выводом (в --json тоже): оснастке MMC и любому другому
// клиенту нужен текст словами, а не код события — а словарь должен быть один.
type Alert struct {
	Title      string         `json:"title"`
	ID         string         `json:"id"`
	Class      string         `json:"class"`
	Type       string         `json:"type"`
	Severity   string         `json:"severity"`
	SourceName string         `json:"source_name"`
	Payload    map[string]any `json:"payload"`
	CreatedAt  string         `json:"created_at"`
}

// Point — точка в каталоге.
type Point struct {
	ID           string `json:"id"`
	SourceName   string `json:"source_name"`
	SizeBytes    int64  `json:"size_bytes"`
	TrustStatus  string `json:"trust_status"`
	Restorable   bool   `json:"restorable"`
	CreatedAt    string `json:"created_at"`
	SnapshotMode string `json:"snapshot_mode"`
	KeepReason   string `json:"keep_reason"`
}

// Destination — хранилище.
type Destination struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	PluginType string `json:"plugin_type"`
	Space      *struct {
		FreeBytes  int64 `json:"free_bytes"`
		TotalBytes int64 `json:"total_bytes"`
	} `json:"space"`
}

// RemoteAccess — настройка доступа к панели.
type RemoteAccess struct {
	Enabled bool     `json:"enabled"`
	Allow   []string `json:"allow"`
	Listen  string   `json:"listen"`
}

// Options — общие флаги всех команд.
type Options struct {
	URL   string
	Token string
	JSON  bool
}

// Run разбирает аргументы и выполняет команду. Возвращает код выхода:
// 0 — успех, 1 — ошибка, 2 — неверное употребление.
func Run(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		usage(errOut)
		return 2
	}
	cmd, rest := args[0], args[1:]
	opts := &Options{}
	fs := flag.NewFlagSet("archikon "+cmd, flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(&opts.URL, "url", "", "адрес API (по умолчанию http://127.0.0.1:8787)")
	fs.StringVar(&opts.Token, "token", "", "токен оператора (или ARCHIKON_TOKEN)")
	fs.BoolVar(&opts.JSON, "json", false, "вывести ответ API как есть")

	if cmd == "help" || cmd == "--help" || cmd == "-h" {
		usage(out)
		return 0
	}
	if cmd == "version" {
		fmt.Fprintln(out, "archikon "+BuildVersion)
		return 0
	}

	// login и version не требуют токена; остальным нужен клиент.
	client, err := NewClient("", "")
	if err != nil {
		fmt.Fprintln(errOut, "ошибка:", err)
		return 1
	}
	if code := runCommand(cmd, rest, fs, opts, client, out, errOut); code != 0 {
		return code
	}
	return 0
}

func runCommand(cmd string, rest []string, fs *flag.FlagSet, opts *Options, client *Client, out, errOut io.Writer) int {
	switch cmd {
	case "login":
		return cmdLogin(rest, fs, opts, client, out, errOut)
	case "status":
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		client.apply(opts)
		return cmdStatus(client, out, errOut, opts.JSON)
	case "sources":
		all := fs.Bool("all", false, "показать и найденные (не под защитой)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		client.apply(opts)
		return cmdSources(client, out, errOut, opts.JSON, *all)
	case "tasks":
		n := fs.Int("n", 10, "сколько последних задач показать")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		client.apply(opts)
		return cmdTasks(client, out, errOut, opts.JSON, *n)
	case "alerts":
		ackAll := fs.Bool("ack-all", false, "подтвердить все показанные")
		limit := fs.Int("n", 20, "сколько последних показать")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		client.apply(opts)
		return cmdAlerts(client, out, errOut, opts.JSON, *limit, *ackAll)
	case "points":
		source := fs.String("source", "", "только точки этой базы")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		client.apply(opts)
		return cmdPoints(client, out, errOut, opts.JSON, *source)
	case "backup":
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		client.apply(opts)
		if fs.NArg() == 0 {
			fmt.Fprintln(errOut, "укажите базу: archikon backup Колос")
			return 2
		}
		return cmdBackup(client, out, errOut, fs.Arg(0))
	case "restore":
		to := fs.String("to", "", "каталог (для файловой базы) или имя базы (для SQL)")
		point := fs.String("point", "", "id точки; не указан — последняя точка базы")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		client.apply(opts)
		if fs.NArg() == 0 && *point == "" {
			fmt.Fprintln(errOut, "укажите базу или --point <id>")
			return 2
		}
		if *to == "" {
			fmt.Fprintln(errOut, "нужен --to: куда восстанавливать")
			return 2
		}
		return cmdRestore(client, out, errOut, fs.Arg(0), *point, *to)
	case "access":
		enable := fs.Bool("enable", false, "открыть панель для сети")
		disable := fs.Bool("disable", false, "закрыть панель для сети")
		allow := fs.String("allow", "", "адреса через запятую: 192.168.1.5,192.168.1.0/24")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		client.apply(opts)
		return cmdAccess(client, out, errOut, *enable, *disable, *allow)
	case "doctor":
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		client.apply(opts)
		return cmdDoctor(client, out, errOut)
	default:
		fmt.Fprintf(errOut, "неизвестная команда %q\n\n", cmd)
		usage(errOut)
		return 2
	}
}

// apply — перенести флаги и токен в клиент.
func (c *Client) apply(opts *Options) {
	if opts.URL != "" {
		c.Base = strings.TrimRight(opts.URL, "/")
	}
	if opts.Token != "" {
		c.Token = opts.Token
	}
}

func cmdLogin(rest []string, fs *flag.FlagSet, opts *Options, client *Client, out, errOut io.Writer) int {
	token := fs.String("t", "", "токен оператора")
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	t := firstNonEmpty(*token, opts.Token)
	if t == "" {
		fmt.Fprintln(errOut, "нужен токен: archikon login --token ark_…")
		return 2
	}
	client.apply(opts)
	client.Token = t
	var st State
	if err := client.Get("/me", nil); err != nil {
		// /me может требовать токен — проверяем именно им.
		if errors.Is(err, ErrUnauthorized) {
			fmt.Fprintln(errOut, "токен не подошёл")
			return 1
		}
	}
	if err := SaveConfig(Config{Base: client.Base, Token: t}); err != nil {
		fmt.Fprintln(errOut, "не сохранить настройки:", err)
		return 1
	}
	if err := client.Get("/state", &st); err == nil {
		fmt.Fprintf(out, "Готово: %s, режим %s. Токен сохранён для %s.\n", client.Base, st.Mode, client.Base)
	} else {
		fmt.Fprintf(out, "Токен сохранён для %s.\n", client.Base)
	}
	return 0
}

func cmdStatus(client *Client, out, errOut io.Writer, asJSON bool) int {
	var st State
	if err := client.Get("/state", &st); err != nil {
		return fail(errOut, err)
	}
	var sources []Source
	sourcesErr := client.Get("/sources", &sources)
	var dests []Destination
	_ = client.Get("/destinations", &dests)
	var remote RemoteAccess
	_ = client.Get("/settings/remote", &remote)
	var alerts []Alert
	_ = client.Get("/alerts", &alerts)

	if asJSON {
		return writeJSON(out, map[string]any{
			"state": st, "sources": sources, "destinations": dests,
			"remote_access": remote, "alerts": alerts,
		})
	}

	protected, withPoints := 0, 0
	for _, s := range sources {
		if s.Status == "OK" || s.Status == "DEGRADED" {
			protected++
		}
		if s.SizeBytes > 0 {
			withPoints++
		}
	}
	mode := st.Mode
	switch mode {
	case "NORMAL":
		mode = "работает"
	case "LOCKED":
		mode = "заблокирован (нужна фраза)"
	case "RECOVERY":
		mode = "чистый инстанс (нужно восстановление)"
	}

	fmt.Fprintln(out, "Архикон "+st.Version+", режим: "+mode)
	fmt.Fprintf(out, "API: %s\n", client.Base)
	if remote.Listen != "" {
		access := "только с этой машины"
		if remote.Enabled {
			access = "из сети"
			if len(remote.Allow) > 0 {
				access += ": " + strings.Join(remote.Allow, ", ")
			}
		}
		fmt.Fprintf(out, "Панель: %s (%s)\n", remote.Listen, access)
	}
	if errors.Is(sourcesErr, ErrUnauthorized) {
		// Врать «0 баз» нельзя: ноль из-за отсутствия токена и ноль из-за пустого
		// инстанса — разные вещи, и вторая требует совсем других действий.
		fmt.Fprintln(out, "Базы: нужен токен оператора (archikon login --token ark_…)")
	} else {
		fmt.Fprintf(out, "Баз под защитой: %d из %d найденных\n", protected, len(sources))
	}
	if withPoints != 0 {
		fmt.Fprintf(out, "Баз с копиями: %d\n", withPoints)
	}
	var openAlerts int
	for _, a := range alerts {
		if a.Class != "INFO" {
			openAlerts++
		}
	}
	fmt.Fprintf(out, "Алертов, требующих внимания: %d\n", openAlerts)
	for _, d := range dests {
		line := fmt.Sprintf("Хранилище %s (%s)", d.Name, d.PluginType)
		if d.Space != nil && d.Space.TotalBytes > 0 {
			line += fmt.Sprintf(": свободно %s из %s", humanBytes(d.Space.FreeBytes), humanBytes(d.Space.TotalBytes))
		}
		fmt.Fprintln(out, line)
	}
	return 0
}

func cmdSources(client *Client, out, errOut io.Writer, asJSON, all bool) int {
	var sources []Source
	if err := client.Get("/sources", &sources); err != nil {
		return fail(errOut, err)
	}
	if asJSON {
		return writeJSON(out, sources)
	}
	now := time.Now()
	var rows [][]string
	for _, s := range sources {
		if !all && s.Status == "DISCOVERED" {
			continue
		}
		cfg := "—"
		if s.Configuration != nil && s.Configuration.Name != "" {
			cfg = s.Configuration.Name
			if s.Configuration.Version != "" {
				cfg += " " + s.Configuration.Version
			}
			if s.Configuration.UpdateIncomplete {
				cfg += " (обновление не завершено)"
			}
		}
		size := "—"
		if s.SizeBytes > 0 {
			size = humanBytes(s.SizeBytes)
		}
		rows = append(rows, []string{s.Name, statusWord(s.Status), cfg, size, truncate(s.Coordinate, 46)})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "Баз нет: проверьте каталоги в «Настройки → Где искать базы».")
		return 0
	}
	_ = now
	fmt.Fprint(out, table([]string{"База", "Состояние", "Конфигурация", "Размер", "Где"}, rows))
	fmt.Fprintf(out, "\nВсего: %d\n", len(rows))
	return 0
}

func cmdTasks(client *Client, out, errOut io.Writer, asJSON bool, n int) int {
	var tasks []Task
	if err := client.Get("/tasks", &tasks); err != nil {
		return fail(errOut, err)
	}
	if asJSON {
		return writeJSON(out, tasks)
	}
	now := time.Now()
	var rows [][]string
	for i, t := range tasks {
		if i >= n {
			break
		}
		when := humanAge(parseTime(t.StartedAt), now)
		detail := ""
		if t.Progress != nil && t.Status == "RUNNING" {
			detail = fmt.Sprintf("%s %d%%", t.Progress.Phase, t.Progress.Percent)
		} else if t.Error != "" {
			detail = truncate(t.Error, 70)
		}
		rows = append(rows, []string{t.SourceName, taskWord(t.Status), when, detail})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "Задач ещё не было.")
		return 0
	}
	fmt.Fprint(out, table([]string{"База", "Итог", "Когда", "Подробности"}, rows))
	return 0
}

func cmdAlerts(client *Client, out, errOut io.Writer, asJSON bool, limit int, ackAll bool) int {
	var alerts []Alert
	if err := client.Get("/alerts", &alerts); err != nil {
		return fail(errOut, err)
	}
	for i := range alerts {
		// Заголовок приходит из API (ядро: тот же текст, что уходит в каналы).
		// Свой словарь — запасной путь для старых демонов.
		if alerts[i].Title == "" {
			alerts[i].Title = reasonWords(alerts[i])
		}
	}
	if asJSON && !ackAll {
		return writeJSON(out, alerts)
	}
	now := time.Now()
	var rows [][]string
	var shown []string
	for i, a := range alerts {
		if i >= limit {
			break
		}
		// В таблицу — тот же текст, что уходит в каналы (его отдаёт API).
		// reasonWords — запасной путь для старых демонов.
		text := a.Title
		if text == "" {
			text = reasonWords(a)
		}
		rows = append(rows, []string{
			severityWord(a.Severity), a.SourceName, truncate(text, 60),
			humanAge(parseTime(a.CreatedAt), now),
		})
		shown = append(shown, a.ID)
	}
	if len(rows) > 0 {
		fmt.Fprint(out, table([]string{"Важность", "База", "Что случилось", "Когда"}, rows))
	} else {
		fmt.Fprintln(out, "Алертов нет.")
	}
	if ackAll && len(shown) > 0 {
		var res struct {
			Acked   int `json:"acked"`
			Already int `json:"already"`
		}
		if err := client.Post("/alerts/ack", map[string]any{"ids": shown}, &res); err != nil {
			return fail(errOut, err)
		}
		fmt.Fprintf(out, "\nПодтверждено: %d (уже были подтверждены: %d)\n", res.Acked, res.Already)
	} else if len(rows) > 0 {
		fmt.Fprintf(out, "\nВсего: %d. Подтвердить показанные: archikon alerts --ack-all\n", len(alerts))
	}
	return 0
}

// reasonWords — причина алерта словами: в консоли код события бесполезен.
func reasonWords(a Alert) string {
	if a.Payload != nil {
		for _, key := range []string{"reason", "причина", "reasons", "что_сделать"} {
			if v, ok := a.Payload[key]; ok {
				switch val := v.(type) {
				case string:
					if val != "" {
						return val
					}
				case []any:
					var parts []string
					for _, item := range val {
						if s, ok := item.(string); ok {
							parts = append(parts, s)
						}
					}
					if len(parts) > 0 {
						return strings.Join(parts, "; ")
					}
				}
			}
		}
	}
	return alertTitle(a)
}

// alertTitle — что случилось, словами. Код события в консоли бесполезен:
// «NO_BACKUP_FOR_DAYS» оператору ни о чём не говорит, а «давно нет копии» — да.
// Держим короткий словарь здесь, а не тянем ядро в консоль: клиент не должен
// зависеть от внутренностей демона.
func alertTitle(a Alert) string {
	switch a.Type {
	case "NO_BACKUP_FOR_DAYS":
		if hours, ok := a.Payload["часов_без_копии"].(float64); ok && hours > 0 {
			return fmt.Sprintf("давно нет копии (%d ч)", int(hours))
		}
		return "давно нет копии"
	case "BACKUP_FAILED":
		return "копия не снялась"
	case "SOURCE_NOT_READY":
		return "база не готова к копии"
	case "PREFLIGHT_REFUSED":
		return "копия не началась"
	case "LOW_SPACE":
		return "мало места в хранилище"
	case "INTEGRITY_FAILED":
		return "копия повреждена"
	case "VERIFY_REGRESSION":
		return "проверка восстановления ухудшилась"
	case "SELFBACKUP_FAILED":
		return "самобэкап не отработал"
	case "SELFBACKUP_NOT_CONFIGURED":
		return "самобэкап не настроен"
	case "ROTATION_DONE":
		return "ротация удалила старые точки"
	case "DESTRUCTIVE_RESTORE_DONE":
		return "восстановление затёрло базу"
	case "OVERWRITE_DETECTED":
		return "обнаружено затирание"
	case "FORK_CREATED":
		return "появился форк базы"
	default:
		return a.Type
	}
}

func cmdPoints(client *Client, out, errOut io.Writer, asJSON bool, source string) int {
	var points []Point
	if err := client.Get("/catalog", &points); err != nil {
		return fail(errOut, err)
	}
	if asJSON {
		return writeJSON(out, points)
	}
	now := time.Now()
	var rows [][]string
	for _, p := range points {
		if source != "" && !strings.EqualFold(p.SourceName, source) {
			continue
		}
		trust := "не проверена"
		if p.Restorable {
			trust = "проверена"
		}
		mode := p.SnapshotMode
		if mode == "" {
			mode = "—"
		}
		rows = append(rows, []string{
			p.SourceName, humanAge(parseTime(p.CreatedAt), now), humanBytes(p.SizeBytes), trust, mode,
		})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "Точек нет.")
		return 0
	}
	fmt.Fprint(out, table([]string{"База", "Когда", "Размер", "Проверка", "Снимок"}, rows))
	fmt.Fprintf(out, "\nТочек: %d\n", len(rows))
	return 0
}

func cmdBackup(client *Client, out, errOut io.Writer, name string) int {
	var sources []Source
	if err := client.Get("/sources", &sources); err != nil {
		return fail(errOut, err)
	}
	var target *Source
	for i := range sources {
		if strings.EqualFold(sources[i].Name, name) || sources[i].NativeID == name {
			target = &sources[i]
			break
		}
	}
	if target == nil {
		fmt.Fprintf(errOut, "база %q не найдена. Список: archikon sources --all\n", name)
		return 1
	}
	var res struct {
		TaskID string `json:"task_id"`
	}
	if err := client.Post("/sources/"+target.NativeID+"/backup", map[string]any{}, &res); err != nil {
		return fail(errOut, err)
	}
	fmt.Fprintf(out, "Копия %s поставлена в работу (задача %s).\nХод: archikon tasks\n", target.Name, res.TaskID)
	return 0
}

func cmdRestore(client *Client, out, errOut io.Writer, name, pointID, to string) int {
	if pointID == "" {
		var points []Point
		if err := client.Get("/catalog", &points); err != nil {
			return fail(errOut, err)
		}
		for _, p := range points {
			if strings.EqualFold(p.SourceName, name) {
				pointID = p.ID
				break
			}
		}
		if pointID == "" {
			fmt.Fprintf(errOut, "у базы %q нет точек. Проверьте: archikon points\n", name)
			return 1
		}
	}
	body := map[string]any{
		"point_id":          pointID,
		"target_coordinate": to,
		"target_database":   to,
		"idempotency_key":   fmt.Sprintf("cli-%d", time.Now().UnixNano()),
	}
	var res struct {
		RestoreID string `json:"restore_id"`
		Status    string `json:"status"`
	}
	if err := client.Post("/restores", body, &res); err != nil {
		return fail(errOut, err)
	}
	fmt.Fprintf(out, "Восстановление запущено: точка %s → %s (id %s).\n", pointID, to, res.RestoreID)
	return 0
}

func cmdAccess(client *Client, out, errOut io.Writer, enable, disable bool, allow string) int {
	if !enable && !disable {
		var ra RemoteAccess
		if err := client.Get("/settings/remote", &ra); err != nil {
			return fail(errOut, err)
		}
		state := "закрыт (только эта машина)"
		if ra.Enabled {
			state = "открыт"
			if len(ra.Allow) > 0 {
				state += ": " + strings.Join(ra.Allow, ", ")
			}
		}
		fmt.Fprintf(out, "Доступ к панели: %s\nСлушает: %s\n", state, ra.Listen)
		return 0
	}
	var list []string
	for _, part := range strings.Split(allow, ",") {
		if p := strings.TrimSpace(part); p != "" {
			list = append(list, p)
		}
	}
	body := map[string]any{"enabled": enable && !disable, "allow": list}
	var res struct {
		Enabled         bool     `json:"enabled"`
		Allow           []string `json:"allow"`
		Listen          string   `json:"listen"`
		Restarted       bool     `json:"restarted"`
		RestartRequired bool     `json:"restart_required"`
		FirewallError   string   `json:"firewall_error"`
	}
	if err := client.Put("/settings/remote", body, &res); err != nil {
		return fail(errOut, err)
	}
	if res.Enabled {
		fmt.Fprintf(out, "Доступ открыт (%s)", res.Listen)
		if len(res.Allow) > 0 {
			fmt.Fprintf(out, " для %s", strings.Join(res.Allow, ", "))
		}
		fmt.Fprintln(out)
	} else {
		fmt.Fprintln(out, "Доступ закрыт: панель снова только с этой машины.")
	}
	if res.Restarted {
		fmt.Fprintln(out, "Служба перезапускается — панель поднимется через несколько секунд.")
	}
	if res.RestartRequired {
		fmt.Fprintln(out, "Служба слушает только 127.0.0.1: нужен перезапуск с другим адресом.")
	}
	if res.FirewallError != "" {
		fmt.Fprintln(out, "Правило файрвола не применено:", res.FirewallError)
	}
	return 0
}

// cmdDoctor — быстрая проверка здоровья: то, с чего начинают разбор.
// autoUnlockState — ответ GET /settings/auto-unlock (нужен doctor-у).
type autoUnlockState struct {
	Enabled   bool `json:"enabled"`
	Supported bool `json:"supported"`
}

func cmdDoctor(client *Client, out, errOut io.Writer) int {
	var st State
	if err := client.Get("/state", &st); err != nil {
		fmt.Fprintln(out, "✗ инстанс не отвечает:", err)
		fmt.Fprintln(out, "  проверьте: служба запущена? адрес верный? archikon status --url …")
		return 1
	}
	fmt.Fprintf(out, "✓ инстанс отвечает, режим %s, версия %s\n", st.Mode, st.Version)
	if st.Mode == "LOCKED" {
		fmt.Fprintln(out, "✗ инстанс заблокирован: копии не снимаются, пока не введена фраза")
		fmt.Fprintln(out, "  включите авторазблокировку: панель → Настройки → Passphrase → Запуск службы")
	} else {
		// «Работает сейчас» и «продолжит работать после перезагрузки» — разные
		// вещи: без авторазблокировки ребут останавливает копии до ручного входа.
		var au autoUnlockState
		if err := client.Get("/settings/auto-unlock", &au); err == nil && au.Supported && !au.Enabled {
			fmt.Fprintln(out, "! авторазблокировка выключена: после перезагрузки сервера копии встанут, пока не введут фразу")
			fmt.Fprintln(out, "  включить: на экране входа панели — галочка «Разблокировать автоматически»")
		}
	}

	var sources []Source
	if err := client.Get("/sources", &sources); err == nil {
		fmt.Fprintf(out, "✓ источников: %d\n", len(sources))
		var notReady []string
		for _, s := range sources {
			if s.Status != "OK" && s.Status != "DISCOVERED" {
				notReady = append(notReady, s.Name+" ("+statusWord(s.Status)+")")
			}
		}
		if len(notReady) > 0 {
			fmt.Fprintf(out, "! не готовы к копии: %s\n", strings.Join(notReady, ", "))
		}
	}

	var dests []Destination
	if err := client.Get("/destinations", &dests); err == nil {
		if len(dests) == 0 {
			fmt.Fprintln(out, "✗ хранилищ нет: копиям некуда идти")
		}
		for _, d := range dests {
			line := fmt.Sprintf("✓ хранилище %s (%s)", d.Name, d.PluginType)
			if d.Space != nil && d.Space.TotalBytes > 0 {
				pct := float64(d.Space.FreeBytes) / float64(d.Space.TotalBytes) * 100
				line += fmt.Sprintf(": свободно %.1f%%", pct)
				if pct < 5 {
					line += " — мало места!"
				}
			}
			fmt.Fprintln(out, line)
		}
	}

	var alerts []Alert
	if err := client.Get("/alerts", &alerts); err == nil {
		high := 0
		for _, a := range alerts {
			if strings.EqualFold(a.Severity, "HIGH") {
				high++
			}
		}
		if high > 0 {
			fmt.Fprintf(out, "! важных алертов: %d — смотрите archikon alerts\n", high)
		} else {
			fmt.Fprintln(out, "✓ важных алертов нет")
		}
	}
	return 0
}

func fail(errOut io.Writer, err error) int {
	if errors.Is(err, ErrUnauthorized) {
		fmt.Fprintln(errOut, "нужен токен оператора: archikon login --token ark_…")
		return 1
	}
	fmt.Fprintln(errOut, "ошибка:", err)
	return 1
}

func writeJSON(out io.Writer, v any) int {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return 1
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprint(w, `Архикон — консоль управления.

  archikon status                     состояние инстанса и хранилищ
  archikon sources [--all]            базы: состояние, конфигурация, размер
  archikon tasks [-n 10]              последние задачи копий
  archikon alerts [-n 20] [--ack-all] алерты и их подтверждение
  archikon points [--source Имя]      точки в каталоге
  archikon backup <База>              снять копию сейчас
  archikon restore <База> --to <куда> восстановить (последнюю точку)
  archikon restore --point <id> --to <куда>
  archikon access [--enable --allow 192.168.1.5] [--disable]
  archikon doctor                     быстрая проверка здоровья
  archikon login --token ark_…        сохранить адрес и токен

Общие флаги: --url <адрес API>, --token <токен>, --json.
Адрес и токен также берутся из ARCHIKON_URL и ARCHIKON_TOKEN.
`)
}
