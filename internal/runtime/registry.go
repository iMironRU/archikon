// Package runtime — сборка живых плагинов и стратегий из строк в БД.
//
// Ядро работает с контрактами (`sdk.StoragePlugin`, `sdk.MethodStrategy`), а
// знать, что за строкой `plugin_type='local'` стоит именно эта реализация, —
// работа реестра. Добавление нового назначения не должно править ядро (§9.5).
package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	goruntime "runtime"
	"strings"
	"sync"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/methods/mssql"
	"github.com/archikon/archikon/internal/methods/pgdump"
	"github.com/archikon/archikon/internal/methods/vss"
	"github.com/archikon/archikon/internal/onec"
	"github.com/archikon/archikon/internal/plugins/ftp"
	"github.com/archikon/archikon/internal/plugins/local"
	"github.com/archikon/archikon/internal/plugins/s3"
	"github.com/archikon/archikon/internal/plugins/sftp"
	"github.com/archikon/archikon/internal/plugins/yadisk"
	"github.com/archikon/archikon/internal/throttle"
	"github.com/archikon/archikon/pkg/sdk"
)

var (
	ErrUnknownPlugin      = errors.New("тип плагина не зарегистрирован")
	ErrDestinationMissing = errors.New("назначение не найдено")
	ErrNoMethod           = errors.New("нет реализации метода под этот источник")
)

// StorageFactory поднимает плагин по описанию подключения из R_Destinations.
// Секреты сюда не попадают: creds ядро передаёт в каждый вызов отдельно.
type StorageFactory func(endpoint json.RawMessage) (sdk.StoragePlugin, error)

// Secrets — то, что реестру нужно от связки ключей.
type Secrets interface {
	Secret(ctx context.Context, scope, ownerRef string) ([]byte, error)
}

// Registry отдаёт ядру готовые к работе плагины назначений.
// Реализует core.Destinations.
type Registry struct {
	db      *sql.DB
	secrets Secrets

	mu        sync.Mutex
	factories map[string]StorageFactory
	cache     map[string]cachedDestination
}

func NewRegistry(db *sql.DB, secrets Secrets) *Registry {
	r := &Registry{
		db:        db,
		secrets:   secrets,
		factories: map[string]StorageFactory{},
		cache:     map[string]cachedDestination{},
	}
	r.factories[sdk.StorageLocal] = newLocalStorage
	r.factories[sdk.StorageS3] = newS3Storage
	r.factories[sdk.StorageSFTP] = newSFTPStorage
	r.factories[sdk.StorageFTP] = newFTPStorage
	r.factories[sdk.StorageYandexDisk] = newYandexDiskStorage
	return r
}

// Register добавляет реализацию назначения. Ядро при этом не меняется —
// в этом и смысл контракта (§9.5).
func (r *Registry) Register(pluginType string, factory StorageFactory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factories[pluginType] = factory
}

// BuildStorage поднимает плагин напрямую из типа и описания подключения, минуя
// R_Destinations. Нужен DR-bootstrap (§6.2): реестр назначений в тот момент
// пуст (состояния ещё нет), а creds админ ввёл вручную.
func BuildStorage(pluginType string, endpoint json.RawMessage) (sdk.StoragePlugin, error) {
	switch pluginType {
	case sdk.StorageLocal:
		return newLocalStorage(endpoint)
	case sdk.StorageS3:
		return newS3Storage(endpoint)
	case sdk.StorageSFTP:
		return newSFTPStorage(endpoint)
	case sdk.StorageFTP:
		return newFTPStorage(endpoint)
	case sdk.StorageYandexDisk:
		return newYandexDiskStorage(endpoint)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnknownPlugin, pluginType)
	}
}

// For — плагин и креды по идентификатору назначения.
//
// Отсутствие секрета не ошибка: локальной папке креды не нужны. Плагин,
// которому они нужны, откажет сам и с внятной причиной — реестр не берётся
// угадывать это за него.
//
// Если у назначения задано ограничение скорости (throttle_bps), плагин отдаётся
// в обёртке: заливка и чтение идут не быстрее полосы (design-doc §0.1, v1.6).
// Восстановлению полоса не мешает — ему отдаёт плагин Unthrottled.
func (r *Registry) For(ctx context.Context, destinationID string) (sdk.StoragePlugin, []byte, error) {
	return r.resolve(ctx, destinationID, true)
}

// Unthrottled — те же назначения без ограничения скорости. Для восстановления:
// при аварии важна скорость, а не бережность к каналу.
func (r *Registry) Unthrottled() Unthrottled { return Unthrottled{r: r} }

// Unthrottled реализует core.Destinations без ограничения скорости.
type Unthrottled struct{ r *Registry }

func (u Unthrottled) For(ctx context.Context, destinationID string) (sdk.StoragePlugin, []byte, error) {
	return u.r.resolve(ctx, destinationID, false)
}

// cachedDestination — поднятый плагин и он же с ограничением скорости (если
// оно задано; иначе это один и тот же плагин). Ограничитель живёт в кэше —
// значит, полоса одна на назначение для всех потребителей.
type cachedDestination struct {
	raw, limited sdk.StoragePlugin
}

func (r *Registry) resolve(ctx context.Context, destinationID string, limited bool) (sdk.StoragePlugin, []byte, error) {
	r.mu.Lock()
	cached, ok := r.cache[destinationID]
	r.mu.Unlock()

	if !ok {
		built, err := r.build(ctx, destinationID)
		if err != nil {
			return nil, nil, err
		}
		r.mu.Lock()
		r.cache[destinationID] = built
		r.mu.Unlock()
		cached = built
	}

	creds, err := r.secrets.Secret(ctx, crypto.ScopeDestination, destinationID)
	if err != nil && !errors.Is(err, crypto.ErrSecretNotFound) {
		return nil, nil, err
	}
	if limited {
		return cached.limited, creds, nil
	}
	return cached.raw, creds, nil
}

func (r *Registry) build(ctx context.Context, destinationID string) (cachedDestination, error) {
	var (
		pluginType string
		endpoint   string
		bps        sql.NullInt64
		schedule   sql.NullString
	)
	err := r.db.QueryRowContext(ctx,
		`SELECT plugin_type, connection_endpoint, throttle_bps, throttle_schedule FROM R_Destinations WHERE id = ?`,
		destinationID).Scan(&pluginType, &endpoint, &bps, &schedule)
	if errors.Is(err, sql.ErrNoRows) {
		return cachedDestination{}, fmt.Errorf("%w: %s", ErrDestinationMissing, destinationID)
	}
	if err != nil {
		return cachedDestination{}, fmt.Errorf("прочитать назначение %s: %w", destinationID, err)
	}

	r.mu.Lock()
	factory, ok := r.factories[pluginType]
	r.mu.Unlock()
	if !ok {
		return cachedDestination{}, fmt.Errorf("%w: %s", ErrUnknownPlugin, pluginType)
	}

	plugin, err := factory(json.RawMessage(endpoint))
	if err != nil {
		return cachedDestination{}, fmt.Errorf("поднять назначение %s (%s): %w", destinationID, pluginType, err)
	}
	// Скорость: обычное ограничение плюс расписание (v1.7). Расписание
	// проверено при записи; не разобралось сейчас — громкий отказ, а не тихая
	// заливка на полной скорости в часы, когда канал нужен людям.
	sched, err := throttle.ParseSchedule([]byte(schedule.String))
	if err != nil {
		return cachedDestination{}, fmt.Errorf("назначение %s: %w", destinationID, err)
	}
	settings := throttle.Settings{DefaultBPS: bps.Int64, Schedule: sched}
	built := cachedDestination{raw: plugin, limited: plugin}
	if settings.Limited() {
		built.limited = throttle.Wrap(plugin, throttle.FromSettings(settings))
	}
	return built, nil
}

// Invalidate сбрасывает кэш назначения — после правки его настроек.
func (r *Registry) Invalidate(destinationID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.cache, destinationID)
}

func newLocalStorage(endpoint json.RawMessage) (sdk.StoragePlugin, error) {
	var cfg struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(endpoint, &cfg); err != nil {
		return nil, fmt.Errorf("разобрать подключение папки: %w", err)
	}
	if cfg.Path == "" {
		return nil, errors.New("для назначения-папки не задан путь")
	}
	return local.New(cfg.Path)
}

// MergeConnDB собирает ConnectionInfo.ConnDB для стратегии: настройки метода,
// заданные оператором (method_settings: staging, сжатие, раскладка), плюс
// observed-адрес СУБД от 1С (connection_db). Адрес и имя базы — только из
// observed: это то, что сообщила 1С (инв. 10), и настройкой их не подменить.
//
// Локальный адрес СУБД разрешается в хост сервера 1С (v1.31, мастер §15):
// `localhost` в реестре кластера означает не машину Архикона, а ту, где лежит
// реестр, — сканер записывает её в registry_host. Подстановка делается здесь,
// на единственном пути observed → стратегия, чтобы ею же пользовались проба,
// копия, verify и restore.
func MergeConnDB(observed, settings string) (string, error) {
	merged, err := mergeConnDB(observed, settings)
	if err != nil {
		return "", err
	}
	resolved, _, err := resolveLocalDBHost(merged)
	return resolved, err
}

func mergeConnDB(observed, settings string) (string, error) {
	if strings.TrimSpace(settings) == "" {
		return observed, nil
	}
	merged := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(settings), &merged); err != nil {
		return "", fmt.Errorf("разобрать настройки метода: %w", err)
	}
	if strings.TrimSpace(observed) != "" {
		var obs map[string]json.RawMessage
		if err := json.Unmarshal([]byte(observed), &obs); err != nil {
			return "", fmt.Errorf("разобрать подключение к СУБД: %w", err)
		}
		for key, value := range obs {
			merged[key] = value
		}
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("собрать подключение к СУБД: %w", err)
	}
	return string(raw), nil
}

// resolveLocalDBHost подставляет хост сервера 1С вместо локального адреса
// СУБД. Без registry_host подключение остаётся байт в байт прежним: молча
// менять адрес, которого мы не понимаем, нельзя (инв. 10).
func resolveLocalDBHost(cfg string) (string, bool, error) {
	if strings.TrimSpace(cfg) == "" {
		return cfg, false, nil
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal([]byte(cfg), &merged); err != nil {
		return "", false, fmt.Errorf("разобрать подключение к СУБД: %w", err)
	}
	var server, registryHost string
	if raw, ok := merged["server"]; ok {
		if err := json.Unmarshal(raw, &server); err != nil {
			return "", false, fmt.Errorf("разобрать адрес СУБД: %w", err)
		}
	}
	if raw, ok := merged["registry_host"]; ok {
		if err := json.Unmarshal(raw, &registryHost); err != nil {
			return "", false, fmt.Errorf("разобрать хост реестра кластера: %w", err)
		}
	}
	if registryHost == "" || server == "" || !isLocalDBServer(server) {
		return cfg, false, nil
	}
	replaced, err := json.Marshal(onec.WithHost(server, registryHost))
	if err != nil {
		return "", false, err
	}
	merged["server"] = replaced
	raw, err := json.Marshal(merged)
	if err != nil {
		return "", false, fmt.Errorf("собрать подключение к СУБД: %w", err)
	}
	return string(raw), true, nil
}

// isLocalDBServer — адрес СУБД означает «эта же машина» для того, кто его
// записал. Формы разные: `host\instance,port` у MSSQL и `host port=5433` у
// PostgreSQL — порт у второй части самого адреса, и SplitDBServer его не видит.
func isLocalDBServer(server string) bool {
	if strings.Contains(strings.ToLower(server), "port=") {
		host, _ := onec.SplitPGServer(server)
		return onec.IsLoopbackHost(host)
	}
	host, _, _ := onec.SplitDBServer(server)
	return onec.IsLoopbackHost(host)
}

// Methods — подбор реализаций методов с настройками инстанса.
type Methods struct {
	// StateDir — каталог состояния: там стратегии ведут свои журналы
	// (vss — журнал выданных снимков тома, по нему убираются сироты).
	StateDir string
}

// For подбирает реализацию под источник и класс метода из политики.
//
// Отказ здесь — это отказ на этапе настройки или планирования, а не падение
// посреди задачи: несбыточную комбинацию оператор увидит заранее (§8.5).
// Фильтры — в порядке §8.5: движок и класс, затем платформа.
func (m Methods) For(engine, methodClass string) (sdk.MethodStrategy, string, error) {
	return methodFor(engine, methodClass, goruntime.GOOS, m.StateDir)
}

// MethodFor — подбор без каталога состояния. Годится там, где снимков не
// снимают: проверка комбинации, verify, restore.
func MethodFor(engine, methodClass string) (sdk.MethodStrategy, string, error) {
	return Methods{}.For(engine, methodClass)
}

// SweepOrphans убирает следы задач, прерванных падением демона: снимки тома,
// которые стратегия не успела освободить (инв. 23). Зовётся на старте, до
// планировщика.
func (m Methods) SweepOrphans() ([]string, error) {
	return vss.SweepOrphanSnapshots(m.StateDir)
}

func methodFor(engine, methodClass, platform, stateDir string) (sdk.MethodStrategy, string, error) {
	switch {
	case engine == "MSSQL" && methodClass == sdk.ClassPhysical:
		return mssql.New(), "mssql_native", nil
	case engine == "POSTGRESQL" && methodClass == sdk.ClassLogical:
		// pg_dump ходит по сети, платформа Архикона значения не имеет.
		return pgdump.New(), "pg_dump", nil
	case engine == "NONE" && methodClass == sdk.ClassSnapshot:
		// Файловая база: снимок тома. VSS есть только в Windows; снимки
		// LVM/ZFS/btrfs (`fs_snapshot`) — отдельная, ещё не написанная реализация.
		if platform != sdk.PlatformWindows {
			return nil, "", fmt.Errorf("%w: снимок файловой базы на %s — нужен fs_snapshot, он не реализован",
				ErrNoMethod, platform)
		}
		return vss.New(stateDir), "vss", nil
	default:
		return nil, "", fmt.Errorf("%w: движок %s, класс %s", ErrNoMethod, engine, methodClass)
	}
}

func newS3Storage(endpoint json.RawMessage) (sdk.StoragePlugin, error) {
	return s3.New(endpoint)
}

func newSFTPStorage(endpoint json.RawMessage) (sdk.StoragePlugin, error) {
	return sftp.New(endpoint)
}

func newFTPStorage(endpoint json.RawMessage) (sdk.StoragePlugin, error) {
	return ftp.New(endpoint)
}

func newYandexDiskStorage(endpoint json.RawMessage) (sdk.StoragePlugin, error) {
	return yadisk.New(endpoint)
}

// ValidateEndpoint проверяет описание назначения без побочных эффектов: при
// создании хранилища кривой адрес, путь или схема — отказ сразу, а не первой
// ночной копией (v1.20). Папку не создаём — только проверяем, что путь задан.
func ValidateEndpoint(pluginType string, endpoint json.RawMessage) error {
	if pluginType == sdk.StorageLocal {
		var cfg struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(endpoint, &cfg); err != nil {
			return fmt.Errorf("разобрать подключение папки: %w", err)
		}
		if strings.TrimSpace(cfg.Path) == "" {
			return errors.New("для назначения-папки не задан путь")
		}
		return nil
	}
	_, err := BuildStorage(pluginType, endpoint)
	return err
}

// PinHostKey — «доверие при первом подключении» для SFTP (design-doc v1.20):
// ключ сервера не задан — узнаём его отпечаток сейчас и вписываем в описание,
// дальше каждое подключение сверяет ключ с ним. Отпечаток отдаётся оператору:
// сверить с администратором сервера. Для прочих типов описание не меняется.
func PinHostKey(ctx context.Context, pluginType string, endpoint json.RawMessage) (json.RawMessage, string, error) {
	if pluginType != sdk.StorageSFTP {
		return endpoint, "", nil
	}
	var cfg map[string]any
	if err := json.Unmarshal(endpoint, &cfg); err != nil {
		return nil, "", fmt.Errorf("разобрать подключение SFTP: %w", err)
	}
	if key, _ := cfg["host_key"].(string); key != "" {
		return endpoint, key, nil
	}
	host, _ := cfg["host"].(string)
	port := 0
	if p, ok := cfg["port"].(float64); ok {
		port = int(p)
	}
	fingerprint, err := sftp.FetchHostKey(ctx, host, port)
	if err != nil {
		return nil, "", fmt.Errorf("узнать ключ SFTP-сервера %s: %w", host, err)
	}
	cfg["host_key"] = fingerprint
	pinned, err := json.Marshal(cfg)
	if err != nil {
		return nil, "", err
	}
	return pinned, fingerprint, nil
}
