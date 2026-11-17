package runtime

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/archikon/archikon/internal/onec"
)

// Виды разрешения адреса СУБД. Оператору они нужны как ответ на вопрос «почему
// ты стучишься именно сюда», поэтому это часть контракта API, а не отладка.
const (
	// ResolutionAsIs — адрес от 1С осмыслен как есть.
	ResolutionAsIs = "AS_IS"
	// ResolutionAppServer — адрес был локальным для сервера приложений 1С,
	// и мы подставили хост, с которого прочитан реестр кластера (v1.31).
	ResolutionAppServer = "APP_SERVER"
	// ResolutionAlias — сработал алиас оператора (v1.33).
	ResolutionAlias = "ALIAS"
)

// Resolution — что записала 1С и куда Архикон реально подключается.
//
// Топология из трёх ролей (машина Архикона, сервер приложений 1С, сервер СУБД)
// не выводится из одного адреса: адрес — наблюдаемый факт от 1С (инв. 10), а
// «куда идти» зависит ещё и от того, откуда прочитан реестр и что знает
// оператор о сети клиента.
type Resolution struct {
	// AppServer — хост, с которого прочитан реестр кластера (пусто, если
	// реестр локальный или база найдена иначе).
	AppServer string `json:"app_server,omitempty"`
	// Observed — адрес СУБД так, как его записала 1С.
	Observed string `json:"observed,omitempty"`
	// Resolved — адрес, по которому Архикон будет подключаться.
	Resolved string `json:"resolved,omitempty"`
	// Kind — почему получилось так (ResolutionAsIs / AppServer / Alias).
	Kind string `json:"kind,omitempty"`
	// Alias — какой алиас сработал ("имя → адрес"), если сработал.
	Alias string `json:"alias,omitempty"`
}

// Applied — адрес от 1С не годился как есть, и мы его заменили.
func (r Resolution) Applied() bool { return r.Kind == ResolutionAppServer || r.Kind == ResolutionAlias }

// DBObserved — то, что Архикон знает о подключении к СУБД из connection_db.
type DBObserved struct {
	Server       string `json:"server"`
	Database     string `json:"database"`
	RegistryHost string `json:"registry_host,omitempty"`
}

// ParseObserved разбирает connection_db. Пустая строка — не ошибка: у файловой
// базы подключения к СУБД нет.
func ParseObserved(connDB string) (DBObserved, error) {
	if strings.TrimSpace(connDB) == "" {
		return DBObserved{}, nil
	}
	var obs DBObserved
	if err := json.Unmarshal([]byte(connDB), &obs); err != nil {
		return DBObserved{}, fmt.Errorf("разобрать подключение к СУБД: %w", err)
	}
	return obs, nil
}

// ParseAliases разбирает настройку алиасов: {"имя": "host[:port]"}.
//
// Ключ сравнивается без регистра — 1С пишет имена как попало. Значение может
// нести порт: тогда он главнее порта из адреса 1С (другой порт — частая причина
// того, что «сервер тот же, а не коннектится»).
func ParseAliases(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var wrapper struct {
		Aliases map[string]string `json:"aliases"`
	}
	out := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &wrapper); err == nil && wrapper.Aliases != nil {
		for k, v := range wrapper.Aliases {
			out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
		return out, nil
	}
	// Допускаем и «плоскую» форму {"имя": "адрес"} — так настройку удобно
	// писать руками и так её отдаёт PWA.
	var flat map[string]string
	if err := json.Unmarshal([]byte(raw), &flat); err != nil {
		return nil, fmt.Errorf("разобрать алиасы СУБД: %w", err)
	}
	for k, v := range flat {
		out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out, nil
}

// ResolveDB решает, куда подключаться к СУБД этой базы.
//
// Порядок — от самого достоверного к самому общему: алиас оператора (знает сеть
// клиента), затем локальный адрес → хост реестра кластера (знаем, чей это
// `localhost`), иначе адрес от 1С как есть.
func ResolveDB(observedJSON, aliasesJSON, engine string) (Resolution, error) {
	obs, err := ParseObserved(observedJSON)
	if err != nil {
		return Resolution{}, err
	}
	res := Resolution{AppServer: obs.RegistryHost, Observed: obs.Server}
	if obs.Server == "" {
		return res, nil
	}

	aliases, err := ParseAliases(aliasesJSON)
	if err != nil {
		return Resolution{}, err
	}

	host, _, _ := splitDBHost(obs.Server)
	if target, ok := aliases[strings.ToLower(host)]; ok && target != "" {
		// Алиас — тоже адрес в форме 1С: `host` или `host:порт`. Порт из
		// алиаса главнее порта из реестра: «сервер тот же, а порт другой» —
		// частая причина того, что подключение не проходит.
		aliasHost, aliasPort := splitAliasTarget(target)
		if aliasHost == "" {
			aliasHost = target
		}
		resolved := onec.WithHost(obs.Server, aliasHost)
		if aliasPort != "" {
			resolved = withPort(resolved, aliasPort, engine)
		}
		res.Resolved = resolved
		res.Kind = ResolutionAlias
		res.Alias = host + " → " + target
		return res, nil
	}

	if isLocalDBServer(obs.Server) && obs.RegistryHost != "" {
		res.Resolved = onec.WithHost(obs.Server, obs.RegistryHost)
		res.Kind = ResolutionAppServer
		return res, nil
	}

	res.Resolved = obs.Server
	res.Kind = ResolutionAsIs
	return res, nil
}

// splitAliasTarget разбирает адрес из алиаса. Здесь оператор пишет не в форме
// 1С, а по-человечески: `host`, `host:порт` или (для PostgreSQL) `host port=5433`.
func splitAliasTarget(target string) (host, port string) {
	target = strings.TrimSpace(target)
	if strings.Contains(strings.ToLower(target), "port=") {
		return onec.SplitPGServer(target)
	}
	if !strings.Contains(target, `\`) {
		if i := strings.LastIndex(target, ":"); i > 0 {
			return strings.TrimSpace(target[:i]), strings.TrimSpace(target[i+1:])
		}
	}
	h, _, p := onec.SplitDBServer(target)
	return h, p
}

// splitDBHost — хост и порт адреса СУБД в любой из форм 1С.
func splitDBHost(server string) (host, instance, port string) {
	if strings.Contains(strings.ToLower(server), "port=") {
		h, p := onec.SplitPGServer(server)
		return h, "", p
	}
	return onec.SplitDBServer(server)
}

// withPort заменяет порт в адресе, сохраняя хост и экземпляр.
//
// Формы разные: MSSQL — `host\instance,port`, PostgreSQL — `host port=5433`.
// Форму выбирает движок, а не исходный вид адреса: у PostgreSQL адрес в реестре
// может быть записан просто именем, и «host,5434» стратегия не разберёт.
func withPort(server, port, engine string) string {
	if port == "" {
		return server
	}
	if engine == "POSTGRESQL" || strings.Contains(strings.ToLower(server), "port=") {
		host, _ := onec.SplitPGServer(server)
		return host + " port=" + port
	}
	host, instance, _ := onec.SplitDBServer(server)
	out := host
	if instance != "" {
		out += `\` + instance
	}
	return out + "," + port
}
