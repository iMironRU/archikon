package core

import (
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

// Meta — содержимое meta.yml рядом с артефактом (naming §6, мастер §6.2).
//
// Имя файла — ярлык, правда здесь. Файл самодостаточен: потеряв каталог, ядро
// поднимает его из list + fetch(*.meta.yml). Поэтому здесь лежит и настоящее
// имя базы, и координата на момент снятия — то, чего санитизированное имя
// файла не сохраняет.
//
// Ключевого материала здесь нет и быть не может (инв. 27): DEK живёт в
// регистре КлючиТочек. Утёкшее назначение даёт зашифрованные копии и их
// описание, но не способ их прочитать.
type Meta struct {
	ArchikonVersion int        `yaml:"archikon_version"`
	PointID         string     `yaml:"point_id"`
	Source          MetaSource `yaml:"source"`
	Backup          MetaBackup `yaml:"backup"`
	TaskID          string     `yaml:"task_id"`
	Policy          MetaPolicy `yaml:"policy"`
}

type MetaSource struct {
	NativeID string `yaml:"native_id"`
	// Name — НАСТОЯЩЕЕ имя базы, без санитизации: в имени файла оно искажено.
	Name         string `yaml:"name"`
	Engine       string `yaml:"engine"`
	Lineage      string `yaml:"lineage"`
	Coordinate   string `yaml:"coordinate"` // на момент снятия, не текущая
	DataCategory string `yaml:"data_category"`
	// Configuration — что за конфигурация была в базе на момент снятия
	// («БухгалтерияПредприятия 3.0.132.34»). Пусто — не читалась.
	Configuration string `yaml:"configuration,omitempty"`
}

type MetaBackup struct {
	Class      string    `yaml:"class"`
	CreatedAt  time.Time `yaml:"created_at"`
	SizeBytes  int64     `yaml:"size_bytes"`
	HashSHA256 string    `yaml:"hash_sha256"`
	Method     string    `yaml:"method"`
	Encrypted  bool      `yaml:"encrypted"`
	// Immutable — приёмник запирает объект: удалить до срока не сможет никто.
	// Пишется только когда назначение само это подтверждает, а не «на всякий случай».
	Immutable   bool       `yaml:"immutable,omitempty"`
	LockMode    string     `yaml:"lock_mode,omitempty"`
	RetainUntil *time.Time `yaml:"retain_until,omitempty"`
	// Snapshot — как снята копия: файловым базам 1С «тихий» снимок недоступен,
	// и через год по этой записи видно, ждать ли реиндексации после восстановления.
	Snapshot *MetaSnapshot `yaml:"snapshot,omitempty"`
}

// MetaSnapshot — целостность снимка на момент копии (v1.40).
type MetaSnapshot struct {
	Mode   string `yaml:"mode"`
	Paused bool   `yaml:"paused"`
	InUse  bool   `yaml:"in_use_at_snapshot"`
	// Note — словами, что это значит при восстановлении.
	Note string `yaml:"note,omitempty"`
}

type MetaPolicy struct {
	ID      string `yaml:"id"`
	Version int    `yaml:"version"`
}

// MetaVersion — версия формата спутника, а не версия продукта.
const MetaVersion = 1

// Marshal сериализует спутник. Секретов в нём нет по построению: структура
// не имеет полей под ключевой материал.
func (m Meta) Marshal() ([]byte, error) {
	m.ArchikonVersion = MetaVersion
	out, err := yaml.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("сериализовать meta.yml точки %s: %w", m.PointID, err)
	}
	return out, nil
}

// ParseMeta читает спутник — нужен при DR, когда каталога нет и правду
// приходится собирать из самих архивов.
func ParseMeta(raw []byte) (Meta, error) {
	var m Meta
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return Meta{}, fmt.Errorf("разобрать meta.yml: %w", err)
	}
	if m.PointID == "" {
		return Meta{}, fmt.Errorf("в meta.yml нет point_id")
	}
	return m, nil
}
