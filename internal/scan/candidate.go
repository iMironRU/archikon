// Package scan — обнаружение баз 1С.
//
// Основание: archikon.md §6.3, design-doc §5.2.
//
// Сканер отвечает на один вопрос: какие базы вообще есть. Он ничего не решает
// о их природе — распознавание идёт дальше, в ядре, и переходы совершает
// оператор (инв. 12). Здесь только наблюдение (observed, инв. 14).
package scan

import (
	"context"
	"strings"
)

// Тип источника.
const (
	KindFile         = "FILE"
	KindClientServer = "CLIENT_SERVER"
)

// Движок СУБД под клиент-серверной базой.
const (
	EngineMSSQL      = "MSSQL"
	EnginePostgreSQL = "POSTGRESQL"
	EngineNone       = "NONE"
)

// Форма координаты (design-doc §1.2).
const (
	FormLocalPath = "LOCAL_PATH"
	FormUNC       = "UNC"
	FormSQL       = "SQL"
)

// Candidate — найденная база глазами сканера.
//
// Это ещё не Источник: у кандидата нет native_id. Идентичность присваивает
// ядро при первом обнаружении (инв. 6) — заимствовать чужой ключ нельзя,
// даже когда платформа его любезно предлагает.
type Candidate struct {
	// Name — человеческое имя базы, как его знает 1С.
	Name string
	Kind string
	// Engine — движок; для файловых NONE.
	Engine string

	// Coordinate — нормализованная координата: то, что участвует в сравнении
	// «та же база или другая» (инв. 11).
	Coordinate string
	// CoordinateForm — как эту координату читать.
	CoordinateForm string

	// Для клиент-серверных: адрес СУБД и имя базы в ней, как их видит 1С.
	// Это observed-факт (инв. 10), а не наша настройка.
	DBServer string
	DBName   string

	// ConfigName и ConfigVersion — что за конфигурация в файловой базе.
	// Это наблюдение, а не идентичность: конфигурация меняется обновлением,
	// а база при этом остаётся той же.
	ConfigName    string
	ConfigVersion string
	// ConfigFormat и ConfigTables — части отпечатка (v1.42).
	ConfigFormat string
	ConfigTables int
	// ConfigIncomplete — конфигурация в процессе обновления (если помощник это
	// сообщил). Восстановление из такой базы даст то же состояние, поэтому
	// оператору это видно до снятия копии, а не после.
	ConfigIncomplete bool

	// PlatformID — идентификатор, которым базу называет сама платформа
	// (uuid базы в кластере). Хранится как справочная величина: он НЕ наша
	// идентичность и не переживает восстановление из копии (§6.1).
	PlatformID string

	// Path — путь к файловой базе (до нормализации).
	Path string

	// DiscoveredBy — каким поставщиком найдено. Нужно оператору: «база видна
	// только в клиентском списке» и «база есть в реестре кластера» — разной
	// достоверности факты.
	DiscoveredBy string

	// RegistryHost — хост, с которого прочитан реестр кластера (пусто для
	// локального каталога). Адрес СУБД `.`/`localhost` в реестре локален для
	// этого хоста, а не для машины Архикона (v1.31): по нему разрешается
	// подключение к СУБД, координата при этом не меняется.
	RegistryHost string
}

// Provider — источник кандидатов. Их несколько, и какой доступен, зависит от
// того, где стоит Архикон (§6.3).
type Provider interface {
	// Name — как назвать поставщика оператору.
	Name() string
	// Discover возвращает кандидатов. Недоступность источника (нет каталога,
	// нет служб) — это пустой список без ошибки: отсутствие сервера 1С на
	// машине не поломка. Ошибка — когда источник есть, но не читается.
	Discover(ctx context.Context) ([]Candidate, error)
}

// Scan опрашивает поставщиков и сводит кандидатов.
//
// Ошибка одного поставщика не отменяет остальных: srvinfo может быть не
// разобран новой версией платформы, но клиентский список и файлы на диске
// от этого не исчезают. Отказы возвращаются рядом с результатом — молча
// терять их нельзя, пустой инвентарь выглядит как «защищать нечего».
func Scan(ctx context.Context, providers ...Provider) ([]Candidate, map[string]error) {
	var found []Candidate
	failures := map[string]error{}

	for _, provider := range providers {
		candidates, err := provider.Discover(ctx)
		if err != nil {
			failures[provider.Name()] = err
			continue
		}
		found = append(found, candidates...)
	}
	return Dedupe(found), failures
}

// Dedupe схлопывает кандидатов, пришедших от разных поставщиков.
//
// Одна база часто видна и в реестре кластера, и в клиентском списке. Ключ
// склейки — нормализованная координата: имя ненадёжно (его правят), а
// координата и есть то, чем экземпляры различаются (§6.2).
//
// Побеждает более достоверный поставщик: реестр кластера знает про базу
// больше, чем клиентский ярлык.
func Dedupe(candidates []Candidate) []Candidate {
	byCoordinate := map[string]Candidate{}
	order := []string{}

	for _, candidate := range candidates {
		if candidate.Coordinate == "" {
			continue
		}
		previous, seen := byCoordinate[candidate.Coordinate]
		if !seen {
			byCoordinate[candidate.Coordinate] = candidate
			order = append(order, candidate.Coordinate)
			continue
		}
		if rank(candidate.DiscoveredBy) > rank(previous.DiscoveredBy) {
			byCoordinate[candidate.Coordinate] = candidate
		}
	}

	out := make([]Candidate, 0, len(order))
	for _, coordinate := range order {
		out = append(out, byCoordinate[coordinate])
	}
	return out
}

// rank — достоверность поставщика. Реестр кластера — это то, чем платформа
// пользуется сама; клиентский список — всего лишь ярлык у пользователя.
func rank(provider string) int {
	switch {
	case strings.HasPrefix(provider, ProviderSrvInfo):
		return 3
	case strings.HasPrefix(provider, ProviderRas):
		return 3
	case strings.HasPrefix(provider, ProviderFileWalk):
		return 2
	case strings.HasPrefix(provider, ProviderV8i):
		return 1
	default:
		return 0
	}
}

// Имена поставщиков.
const (
	ProviderSrvInfo  = "srvinfo"
	ProviderRas      = "ras"
	ProviderV8i      = "ibases.v8i"
	ProviderFileWalk = "обход каталогов"
)
