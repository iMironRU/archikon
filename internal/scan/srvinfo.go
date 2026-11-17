package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// SrvInfoProvider читает реестр баз кластера из каталога данных сервера 1С.
//
// Это предпочтительный путь для клиент-серверных баз (§6.3): он даёт тип СУБД,
// адрес сервера и имя базы — то, что по инв. 10 положено узнавать от 1С, — и
// не требует ни rac/ras, ни лицензии, ни совпадения версий утилит.
//
// Работает только там, где каталог виден: на хосте сервера 1С либо по сети.
type SrvInfoProvider struct {
	// Roots — каталоги srvinfo. Пусто → стандартные места.
	Roots []string
}

// DefaultSrvInfoRoots — где платформа держит каталог данных кластера по умолчанию.
// Точный путь задаётся ключом -d службы ragent, поэтому список — это догадка,
// а не истина: если оператор поставил кластер иначе, каталог указывается явно.
var DefaultSrvInfoRoots = []string{
	`C:\Program Files\1cv8\srvinfo`,
	`C:\Program Files (x86)\1cv8\srvinfo`,
	`C:\1cv8\srvinfo`,
	"/var/1C/srvinfo",
	"/home/usr1cv8/.1cv8/1C/1cv8",
}

func (p *SrvInfoProvider) Name() string { return ProviderSrvInfo }

// ErrRegistryUnparsed — файл реестра есть, но не разобран.
//
// Отдельная ошибка, а не пустой результат: формат внутренний и меняется между
// версиями платформы. Молчаливо пустой инвентарь опаснее отказа — он выглядит
// как «всё в порядке, защищать нечего».
var ErrRegistryUnparsed = errors.New("реестр кластера не разобран")

func (p *SrvInfoProvider) Discover(ctx context.Context) ([]Candidate, error) {
	roots := p.Roots
	if len(roots) == 0 {
		roots = DefaultSrvInfoRoots
	}

	var (
		found    []Candidate
		problems []string
	)
	for _, root := range roots {
		if _, err := os.Stat(root); err != nil {
			// Нет каталога — на этой машине нет сервера 1С. Это не поломка.
			continue
		}
		// Реестр может лежать по сети: тогда «локальный» адрес СУБД в нём
		// относится к хосту шары, а не к машине Архикона (v1.31).
		registryHost, _ := ShareHost(root)

		registries, err := clusterRegistries(root)
		if err != nil {
			return nil, err
		}
		for _, path := range registries {
			if err := ctx.Err(); err != nil {
				return found, err
			}
			candidates, err := p.readRegistry(path, registryHost)
			if err != nil {
				problems = append(problems, err.Error())
				continue
			}
			found = append(found, candidates...)
		}
	}

	if len(problems) > 0 && len(found) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrRegistryUnparsed, strings.Join(problems, "; "))
	}
	return found, nil
}

// Имена файла реестра кластера. Основной — 1CV8Clst.lst: в него платформа
// пишет изменения (проверено на 8.3.27 — новая база появилась там). Рядом
// лежит 1CV8Clsto.lst — копия от одной из прошлых правок; её берём, только
// если основного нет. Читать оба и объединять нельзя: из устаревшей копии
// всплыли бы удалённые базы (design-doc §0.1, v1.8).
const (
	registryFile     = "1CV8Clst.lst"
	registryFileCopy = "1CV8Clsto.lst"
)

// clusterRegistries — по одному файлу реестра на каталог reg_* кластера.
func clusterRegistries(root string) ([]string, error) {
	dirs, err := filepath.Glob(filepath.Join(root, "reg_*"))
	if err != nil {
		return nil, fmt.Errorf("искать реестры кластера в %s: %w", root, err)
	}
	var out []string
	for _, dir := range dirs {
		for _, name := range []string{registryFile, registryFileCopy} {
			path := filepath.Join(dir, name)
			if _, err := os.Stat(path); err == nil {
				out = append(out, path)
				break
			}
		}
	}
	return out, nil
}

func (p *SrvInfoProvider) readRegistry(path, registryHost string) ([]Candidate, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("прочитать %s: %w", path, err)
	}
	cluster, err := ParseClusterRegistry(string(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cluster.CandidatesForHost(registryHost), nil
}

// ShareHost — хост UNC-пути (`\\srv\share\srvinfo`), если путь сетевой.
// Пусто для локального: там «локальный» адрес СУБД и так означает эту машину.
func ShareHost(root string) (string, bool) {
	r := strings.ReplaceAll(strings.TrimSpace(root), "/", `\`)
	if !strings.HasPrefix(r, `\\`) {
		return "", false
	}
	host := strings.TrimLeft(r, `\`)
	if i := strings.Index(host, `\`); i >= 0 {
		host = host[:i]
	}
	if host == "" || host == "." || strings.EqualFold(host, "localhost") {
		return "", false
	}
	return host, true
}

// Cluster — то, что удалось прочитать из реестра.
type Cluster struct {
	UUID   string
	Name   string
	Port   int
	Server string
	Bases  []ClusterBase
}

// ClusterBase — запись о базе в реестре кластера.
type ClusterBase struct {
	UUID     string
	Name     string
	Descr    string
	DBType   string // как пишет платформа: MSSQLServer / PostgreSQL / …
	DBServer string
	DBName   string
}

// Формат реестра кластера недокументирован: это вложенные списки в фигурных
// скобках. Разбираем ровно те две формы, которые нужны, и не притворяемся,
// что понимаем файл целиком.
var (
	rxCluster = regexp.MustCompile(
		`\{([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})` +
			`,"([^"]*)"\s*,\s*(\d+)\s*,\s*"([^"]*)"`)

	// {uuid,"имя","описание","СУБД","сервер","база","польз","пароль","строка",…
	rxBase = regexp.MustCompile(
		`\{([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})` +
			`,"([^"]*)","([^"]*)","([^"]*)","([^"]*)","([^"]*)"`)
)

// ParseClusterRegistry разбирает содержимое реестра кластера (1CV8Clst.lst).
func ParseClusterRegistry(text string) (Cluster, error) {
	head := rxCluster.FindStringSubmatch(text)
	if head == nil {
		return Cluster{}, fmt.Errorf("%w: не найдено описание кластера", ErrRegistryUnparsed)
	}

	cluster := Cluster{
		UUID:   strings.ToLower(head[1]),
		Name:   head[2],
		Server: head[4],
	}
	if _, err := fmt.Sscanf(head[3], "%d", &cluster.Port); err != nil {
		return Cluster{}, fmt.Errorf("%w: порт кластера %q", ErrRegistryUnparsed, head[3])
	}

	for _, match := range rxBase.FindAllStringSubmatch(text, -1) {
		// Первое совпадение — сам кластер: у него на месте «типа СУБД» стоит
		// номер порта, а не имя движка.
		if strings.EqualFold(match[1], cluster.UUID) {
			continue
		}
		base := ClusterBase{
			UUID:     strings.ToLower(match[1]),
			Name:     match[2],
			Descr:    match[3],
			DBType:   match[4],
			DBServer: match[5],
			DBName:   match[6],
		}
		if base.Name == "" || base.DBName == "" {
			continue
		}
		cluster.Bases = append(cluster.Bases, base)
	}
	return cluster, nil
}

// Candidates переводит записи реестра в кандидатов сканера.
func (c Cluster) Candidates() []Candidate { return c.CandidatesForHost("") }

// CandidatesForHost — то же, но с известным хостом реестра.
//
// «Локальный» адрес СУБД (`.`, `localhost`, `(local)`) в реестре означает хост
// сервера 1С, а не машину Архикона: читая реестр по сети, мы знаем этот хост и
// записываем его кандидату. Координата при этом остаётся как её видит 1С —
// разрешение адреса делает подключение (runtime.MergeConnDB), чтобы не
// переименовывать источники на живой установке (v1.31, мастер §15).
func (c Cluster) CandidatesForHost(registryHost string) []Candidate {
	out := make([]Candidate, 0, len(c.Bases))
	for _, base := range c.Bases {
		engine := engineOf(base.DBType)
		if engine == EngineNone {
			// Движок, которого мы не умеем бэкапить, — не повод молчать о базе,
			// но и притворяться, что умеем, нельзя.
			continue
		}
		out = append(out, Candidate{
			Name:           base.Name,
			Kind:           KindClientServer,
			Engine:         engine,
			Coordinate:     NormalizeDB(engine, base.DBServer, base.DBName),
			CoordinateForm: FormSQL,
			DBServer:       base.DBServer,
			DBName:         base.DBName,
			PlatformID:     base.UUID,
			DiscoveredBy:   ProviderSrvInfo,
			RegistryHost:   registryHost,
		})
	}
	return out
}

// engineOf переводит название СУБД из реестра платформы в наше перечисление.
func engineOf(dbType string) string {
	switch strings.ToLower(strings.TrimSpace(dbType)) {
	case "mssqlserver", "mssql", "microsoftsqlserver":
		return EngineMSSQL
	case "postgresql", "postgres":
		return EnginePostgreSQL
	default:
		return EngineNone
	}
}
