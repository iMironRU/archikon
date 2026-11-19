package intent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/archikon/archikon/internal/naming"
)

// Policy — намерение о защите. Версии forward-only: UPDATE не правит строку,
// а добавляет новую версию и гасит предыдущую. Существующие точки доживают по
// той версии, при которой были сняты (§5.4 design-doc) — потому и не правим.
type Policy struct {
	Name              string          `json:"name"`
	CronSchedule      string          `json:"cron_schedule"`
	Timezone          string          `json:"timezone"`
	MethodClass       string          `json:"method_class"`
	RetentionPreset   string          `json:"retention_preset"`
	RetentionGFS      json.RawMessage `json:"retention_gfs"`
	VerificationRules json.RawMessage `json:"verification_rules"`
	EncryptionEnabled bool            `json:"encryption_enabled"`
	NamingTemplate    string          `json:"naming_template"`
	// MaxParallel — сколько копий по этой политике можно снимать одновременно
	// (v1.45). По умолчанию 1: одна база за раз. Верхняя граница — 4.
	MaxParallel  int      `json:"max_parallel"`
	Destinations []string `json:"destinations"`
	// Channels — устарело (v1.28): адресат определяется классом алерта.
	// Поле ещё принимается от старых клиентов и игнорируется.
	Channels []string `json:"channels,omitempty"`
}

// Destination — намерение о назначении. Креды сюда не входят: они в S_Secrets.
type Destination struct {
	Name         string          `json:"name"`
	PluginType   string          `json:"plugin_type"`
	Endpoint     json.RawMessage `json:"endpoint"`
	Capabilities json.RawMessage `json:"capabilities"`
	ThrottleBPS  *int64          `json:"throttle_bps,omitempty"`
	// ThrottleSchedule — расписание скорости (v1.7): окна поверх throttle_bps.
	ThrottleSchedule json.RawMessage `json:"throttle_schedule,omitempty"`
}

// Channel — канал уведомлений и классы, на которые он подписан.
type Channel struct {
	Name              string   `json:"name"`
	PluginType        string   `json:"plugin_type"`
	SubscribedClasses []string `json:"subscribed_classes"`
	// Config — описание канала без секретов: SMTP-сервер и адреса, чат (v1.26).
	Config json.RawMessage `json:"config,omitempty"`
	// Disabled — канал выключен: не получает и не копит (v1.26).
	Disabled bool `json:"disabled,omitempty"`
}

// SourceDesired — только desired-поля источника. Роль, статус, координата и
// отпечаток сюда не попадают: это observed-проекция сканера (инв. 14),
// восстанавливается пересканом, а не replay'ем.
type SourceDesired struct {
	Name                string  `json:"name"`
	DataCategory        string  `json:"data_category"`
	ActivePolicyID      *string `json:"active_policy_id,omitempty"`
	ActivePolicyVersion *int    `json:"active_policy_version,omitempty"`
	// MethodSettings — настройки метода, которые знает только оператор
	// (staging, сжатие, раскладка при восстановлении), v1.3. Событие несёт
	// desired-состояние целиком: отсутствие — значит «не задано».
	MethodSettings json.RawMessage `json:"method_settings,omitempty"`
}

// Mask — правило исключения (инв. 14).
type Mask struct {
	Name      string `json:"name"`
	Pattern   string `json:"pattern"`
	AppliesTo string `json:"applies_to"`
}

func project(ctx context.Context, tx *sql.Tx, e Event) error {
	switch e.EntityType {
	case EntityPolicy:
		return projectPolicy(ctx, tx, e)
	case EntityDestination:
		return projectDestination(ctx, tx, e)
	case EntityChannel:
		return projectChannel(ctx, tx, e)
	case EntitySourceDesired:
		return projectSourceDesired(ctx, tx, e)
	case EntityMask:
		return projectMask(ctx, tx, e)
	case EntityInstanceSetting:
		return projectInstanceSetting(ctx, tx, e)
	case EntityPointPin:
		return projectPointPin(ctx, tx, e)
	default:
		return fmt.Errorf("%w: %q", ErrUnknownEntity, e.EntityType)
	}
}

func projectPolicy(ctx context.Context, tx *sql.Tx, e Event) error {
	if e.Action == ActionDelete {
		// Политику не стираем: на её версии ссылаются задачи и источники.
		// «Удалена» = ни одной активной версии.
		if _, err := tx.ExecContext(ctx,
			`UPDATE R_Policies SET is_active = 0 WHERE id = ?`, e.EntityID); err != nil {
			return fmt.Errorf("снять политику %s: %w", e.EntityID, err)
		}
		return nil
	}

	var p Policy
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return fmt.Errorf("разобрать политику %s: %w", e.EntityID, err)
	}
	if p.NamingTemplate == "" {
		p.NamingTemplate = naming.DefaultTemplate
	}
	// Валидация при настройке, а не при первом бэкапе: шаблон без {short}/{point_id}
	// не гарантирует уникальность ключа (naming §4).
	if err := naming.ValidateTemplate(p.NamingTemplate); err != nil {
		return fmt.Errorf("шаблон именования политики %s: %w", e.EntityID, err)
	}

	var version int
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM R_Policies WHERE id = ?`, e.EntityID).Scan(&version)
	if err != nil {
		return fmt.Errorf("прочитать версии политики %s: %w", e.EntityID, err)
	}
	version++

	if _, err := tx.ExecContext(ctx,
		`UPDATE R_Policies SET is_active = 0 WHERE id = ?`, e.EntityID); err != nil {
		return fmt.Errorf("погасить прежнюю версию политики %s: %w", e.EntityID, err)
	}

	destinations, err := json.Marshal(orEmpty(p.Destinations))
	if err != nil {
		return fmt.Errorf("сериализовать назначения политики %s: %w", e.EntityID, err)
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO R_Policies
		 (id, version, name, is_active, cron_schedule, timezone, method_class,
		  retention_preset, retention_gfs, verification_rules, encryption_enabled,
		  naming_template, destinations_json, channels_json, max_parallel)
		 VALUES (?,?,?,1,?,?,?,?,?,?,?,?,?,?,?)`,
		e.EntityID, version, p.Name, p.CronSchedule, orDefault(p.Timezone, "UTC"),
		p.MethodClass, p.RetentionPreset, rawOr(p.RetentionGFS, "{}"),
		rawOr(p.VerificationRules, "{}"), boolToInt(p.EncryptionEnabled),
		p.NamingTemplate, string(destinations), "[]", clampParallel(p.MaxParallel))
	if err != nil {
		return fmt.Errorf("создать версию %d политики %s: %w", version, e.EntityID, err)
	}

	// Источники политики переходят на новую версию: новые копии — по новой
	// схеме (мастер §10.4), точки, снятые по прежней, доживают по своим флагам.
	// Без этого источник остался бы на погашенной версии, и планировщик, который
	// берёт только действующие, молча перестал бы его бэкапить (v1.10).
	if _, err := tx.ExecContext(ctx,
		`UPDATE R_Sources SET active_policy_version = ?
		  WHERE active_policy_id = ? AND active_policy_version <> ?`,
		version, e.EntityID, version); err != nil {
		return fmt.Errorf("перевести источники на версию %d политики %s: %w", version, e.EntityID, err)
	}
	return nil
}

func projectDestination(ctx context.Context, tx *sql.Tx, e Event) error {
	if e.Action == ActionDelete {
		// FK от точек не даст снести назначение, где ещё лежат артефакты, —
		// и правильно: иначе каталог начнёт врать про восстановимость.
		// Последний замер места — служебный след самого хранилища (v1.23).
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM S_DestinationSpace WHERE destination_ref = ?`, e.EntityID); err != nil {
			return fmt.Errorf("убрать замер места назначения %s: %w", e.EntityID, err)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM R_Destinations WHERE id = ?`, e.EntityID); err != nil {
			return fmt.Errorf("удалить назначение %s (возможно, на нём живут точки): %w", e.EntityID, err)
		}
		return nil
	}

	var d Destination
	if err := json.Unmarshal(e.Payload, &d); err != nil {
		return fmt.Errorf("разобрать назначение %s: %w", e.EntityID, err)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO R_Destinations (id, name, plugin_type, connection_endpoint, capabilities_json, throttle_bps, throttle_schedule)
		 VALUES (?,?,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET
		     name = excluded.name,
		     plugin_type = excluded.plugin_type,
		     connection_endpoint = excluded.connection_endpoint,
		     capabilities_json = excluded.capabilities_json,
		     throttle_bps = excluded.throttle_bps,
		     throttle_schedule = excluded.throttle_schedule`,
		e.EntityID, d.Name, d.PluginType, rawOr(d.Endpoint, "{}"),
		rawOr(d.Capabilities, "{}"), d.ThrottleBPS, nullableJSON(d.ThrottleSchedule))
	if err != nil {
		return fmt.Errorf("сохранить назначение %s: %w", e.EntityID, err)
	}
	return nil
}

func projectChannel(ctx context.Context, tx *sql.Tx, e Event) error {
	if e.Action == ActionDelete {
		// Очередь доставки канала уходит вместе с ним (v1.26).
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM S_AlertDeliveries WHERE channel_ref = ?`, e.EntityID); err != nil {
			return fmt.Errorf("убрать очередь канала %s: %w", e.EntityID, err)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM R_NotificationChannels WHERE id = ?`, e.EntityID); err != nil {
			return fmt.Errorf("удалить канал %s: %w", e.EntityID, err)
		}
		return nil
	}

	var c Channel
	if err := json.Unmarshal(e.Payload, &c); err != nil {
		return fmt.Errorf("разобрать канал %s: %w", e.EntityID, err)
	}
	classes, err := json.Marshal(orEmpty(c.SubscribedClasses))
	if err != nil {
		return fmt.Errorf("сериализовать подписки канала %s: %w", e.EntityID, err)
	}
	// subscribed_since — с какого момента канал получает алерты: при создании,
	// смене подписки и включении. Иначе канал получил бы архив старого (v1.26).
	_, err = tx.ExecContext(ctx,
		`INSERT INTO R_NotificationChannels
		     (id, name, plugin_type, subscribed_classes, config_json, enabled, subscribed_since)
		 VALUES (?,?,?,?,?,?, CURRENT_TIMESTAMP)
		 ON CONFLICT(id) DO UPDATE SET
		     subscribed_since = CASE
		         WHEN R_NotificationChannels.subscribed_classes <> excluded.subscribed_classes
		           OR (R_NotificationChannels.enabled = 0 AND excluded.enabled = 1)
		           OR R_NotificationChannels.subscribed_since IS NULL
		         THEN CURRENT_TIMESTAMP ELSE R_NotificationChannels.subscribed_since END,
		     name = excluded.name,
		     plugin_type = excluded.plugin_type,
		     subscribed_classes = excluded.subscribed_classes,
		     config_json = excluded.config_json,
		     enabled = excluded.enabled`,
		e.EntityID, c.Name, c.PluginType, string(classes), rawOr(c.Config, "{}"), boolToInt(!c.Disabled))
	if err != nil {
		return fmt.Errorf("сохранить канал %s: %w", e.EntityID, err)
	}
	return nil
}

// projectSourceDesired правит только desired-поля уже обнаруженного источника.
// Источник создаёт сканер, а не намерение: строки нет — событие пропускаем,
// иначе replay на чистом инстансе выдумал бы источники без координат.
func projectSourceDesired(ctx context.Context, tx *sql.Tx, e Event) error {
	if e.Action == ActionDelete {
		if _, err := tx.ExecContext(ctx,
			`UPDATE R_Sources SET active_policy_id = NULL, active_policy_version = NULL,
			                     protected_since = NULL
			  WHERE native_id = ?`, e.EntityID); err != nil {
			return fmt.Errorf("снять источник %s с защиты: %w", e.EntityID, err)
		}
		return freezeDetached(ctx, tx, e.EntityID)
	}

	var s SourceDesired
	if err := json.Unmarshal(e.Payload, &s); err != nil {
		return fmt.Errorf("разобрать источник %s: %w", e.EntityID, err)
	}
	// protected_since — когда источник взяли под защиту (v1.30): ставится, только
	// когда политики не было и она появилась; смена политики отсчёт не сбрасывает,
	// снятие — обнуляет. Время — события журнала, чтобы replay дал то же самое.
	_, err := tx.ExecContext(ctx,
		`UPDATE R_Sources SET
		     name = COALESCE(NULLIF(?, ''), name),
		     data_category = COALESCE(NULLIF(?, ''), data_category),
		     protected_since = CASE
		         WHEN ? IS NULL THEN NULL
		         WHEN active_policy_id IS NULL
		         THEN COALESCE((SELECT event_time FROM S_IntentJournal WHERE id = ?), CURRENT_TIMESTAMP)
		         ELSE protected_since END,
		     active_policy_id = ?,
		     active_policy_version = ?,
		     method_settings = ?
		  WHERE native_id = ?`,
		s.Name, s.DataCategory, s.ActivePolicyID, e.ID,
		s.ActivePolicyID, s.ActivePolicyVersion, nullableJSON(s.MethodSettings), e.EntityID)
	if err != nil {
		return fmt.Errorf("обновить источник %s: %w", e.EntityID, err)
	}
	return nil
}

// freezeDetached — отрыв источника (мастер §10.5, v1.25): новых копий не
// будет, пересчёта слотов тоже — живые точки замораживаются и дальше истекают
// по календарю своей схемы. Последняя проверенная (нет её — последняя живая)
// закрепляется: отрыв не должен молча кончиться нулём копий.
func freezeDetached(ctx context.Context, tx *sql.Tx, sourceID string) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE R_RecoveryPoints SET retention_frozen = 1
		  WHERE source_ref = ? AND artifact_state = 'ALIVE' AND retention_frozen = 0`, sourceID); err != nil {
		return fmt.Errorf("заморозить точки источника %s: %w", sourceID, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE R_RecoveryPoints SET pinned = 1
		  WHERE id = (SELECT id FROM R_RecoveryPoints
		               WHERE source_ref = ? AND artifact_state = 'ALIVE'
		               ORDER BY trust_status = 'CONFIRMED' DESC, created_at DESC LIMIT 1)`, sourceID); err != nil {
		return fmt.Errorf("закрепить последнюю точку источника %s: %w", sourceID, err)
	}
	return nil
}

// PointPin — закрепление точки (v1.25): закреплённую ротация не трогает.
type PointPin struct {
	Pinned bool `json:"pinned"`
}

func projectPointPin(ctx context.Context, tx *sql.Tx, e Event) error {
	var p PointPin
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return fmt.Errorf("разобрать закрепление точки %s: %w", e.EntityID, err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE R_RecoveryPoints SET pinned = ? WHERE id = ? AND artifact_state = 'ALIVE'`,
		boolToInt(p.Pinned), e.EntityID)
	if err != nil {
		return fmt.Errorf("закрепить точку %s: %w", e.EntityID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("точка %s не найдена или уже истекла", e.EntityID)
	}
	return nil
}

func projectMask(ctx context.Context, tx *sql.Tx, e Event) error {
	if e.Action == ActionDelete {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM R_ExclusionMasks WHERE id = ?`, e.EntityID); err != nil {
			return fmt.Errorf("удалить маску %s: %w", e.EntityID, err)
		}
		return nil
	}

	var m Mask
	if err := json.Unmarshal(e.Payload, &m); err != nil {
		return fmt.Errorf("разобрать маску %s: %w", e.EntityID, err)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO R_ExclusionMasks (id, name, pattern, applies_to)
		 VALUES (?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET
		     name = excluded.name,
		     pattern = excluded.pattern,
		     applies_to = excluded.applies_to`,
		e.EntityID, m.Name, m.Pattern, orDefault(m.AppliesTo, "NAME"))
	if err != nil {
		return fmt.Errorf("сохранить маску %s: %w", e.EntityID, err)
	}
	return nil
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func rawOr(r json.RawMessage, def string) string {
	if len(r) == 0 {
		return def
	}
	return string(r)
}

// clampParallel — предел одновременных копий: 1 по умолчанию, не больше 4.
// Значение вне диапазона не роняет запись политики, а приводится к границе:
// политика с «0» не должна остановить резервное копирование целиком.
func clampParallel(n int) int {
	switch {
	case n <= 0:
		return 1
	case n > 4:
		return 4
	default:
		return n
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// nullableJSON — пустой JSON хранится как NULL: «не задано», а не «пустой объект».
func nullableJSON(raw json.RawMessage) any {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return nil
	}
	return trimmed
}

// Ключи настроек инстанса.
const SettingSelfBackup = "selfbackup"

// SettingScan — ключ настройки поиска баз (v1.24).
const SettingScan = "scan"

// SettingUpdates — ключ настройки канала обновлений (v1.35): {"url": "…"}.
// Пустой адрес — проверка выключена (требование закрытых контуров).
const SettingUpdates = "updates"

// SettingDBAliases — ключ настройки «Связь с СУБД»: алиасы адресов (v1.33).
// 1С отдаёт имена, которые не резолвятся из сегмента Архикона; оператор
// переводит их в реальные адреса, и это главнее любых догадок резолвера.
const SettingDBAliases = "db_aliases"

// ScanSetting — где и как часто искать базы (v1.24). Every = "0" — сканер
// выключен. Пустые SrvInfoPaths — стандартные места каталога кластера.
type ScanSetting struct {
	Every        string   `json:"every"`
	SrvInfo      bool     `json:"srvinfo"`
	SrvInfoPaths []string `json:"srvinfo_paths,omitempty"`
	V8i          bool     `json:"v8i"`
	Dirs         []string `json:"dirs,omitempty"`
	// Ras — серверы администрирования 1С (ras, порт 1545) для удалённого
	// обнаружения кластеров. Полные параметры баз требуют учётки администратора
	// кластера (решение 17.11.2026: ras — приоритет, шара srvinfo — запасная).
	Ras []RasServer `json:"ras,omitempty"`
}

// RasServer — сервер ras и учётка администратора кластера для него.
// Password — только на вход (проводной формат): из настройки пароль убирается
// до записи в журнал намерений и хранится в keyring (ScopeRas). В ScanSetting
// остаются только Address и User.
type RasServer struct {
	Address  string `json:"address"`            // host:1545
	User     string `json:"user"`               // администратор кластера 1С
	Password string `json:"password,omitempty"` // wire-only, в журнал не пишется
}

// SelfBackupSetting — куда и как часто самобэкап (v1.11). Пустое назначение —
// самобэкап выключен оператором.
type SelfBackupSetting struct {
	DestinationID string `json:"destination_id"`
	Every         string `json:"every"`
}

// projectInstanceSetting — настройка целиком под своим ключом. Удаление —
// вернуться к умолчанию (переменным окружения).
func projectInstanceSetting(ctx context.Context, tx *sql.Tx, e Event) error {
	if e.Action == ActionDelete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM R_InstanceSettings WHERE key = ?`, e.EntityID); err != nil {
			return fmt.Errorf("сбросить настройку %s: %w", e.EntityID, err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO R_InstanceSettings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		e.EntityID, string(e.Payload)); err != nil {
		return fmt.Errorf("сохранить настройку %s: %w", e.EntityID, err)
	}
	return nil
}
