// Package sdk содержит контракты, по которым ядро Архикона разговаривает с
// внешним миром: стратегии методов бэкапа, плагины хранилищ и уведомлений.
//
// Основание: archikon-design-doc.md §4, archikon.md §8–9.
// Ядро не знает транспорта (инв. 24); реализация объявляет возможности
// манифестом, ядро отказывает или подстраивается ДО запуска.
package sdk

import (
	"context"
	"io"
)

// Класс метода. Концепция живёт классами, реализации сменяемы (инв. 16).
const (
	ClassPhysical = "PHYSICAL"
	ClassLogical  = "LOGICAL"
	ClassSnapshot = "SNAPSHOT"
)

// Уровень консистентности снятой копии.
const (
	ConsistencyApplication = "APPLICATION"
	ConsistencyCrash       = "CRASH"
)

// Платформа реализации.
const (
	PlatformWindows = "windows"
	PlatformLinux   = "linux"
	PlatformAny     = "any"
)

// MethodManifest — статические возможности реализации метода.
// Цепочек и инкремента нет (инв. 3): снимки ФС используются только как полные.
type MethodManifest struct {
	ClassType             string `json:"class_type"`
	ConsistencyLevel      string `json:"consistency_level"`
	SupportsStreaming     bool   `json:"supports_streaming"` // умеет писать в io.Writer
	Platform              string `json:"platform"`
	ProvidesLineage       bool   `json:"provides_lineage"`        // family_guid и т.п.
	ProvidesRestoreSignal bool   `json:"provides_restore_signal"` // restorehistory / pg_controldata
	VerifyRequiresFile    bool   `json:"verify_requires_file"`    // RESTORE VERIFYONLY, chdbfl → нужен путь
	RestoreRequiresFile   bool   `json:"restore_requires_file"`   // RESTORE DATABASE читает файл, не поток
	ManagedCompatible     bool   `json:"managed_compatible"`
}

// ProduceTarget — куда писать копию. Решает ядро (инв. 24).
// Заполнено строго одно поле.
type ProduceTarget struct {
	Writer    io.Writer // потоковый режим: подключён к Put() плагина через io.Pipe
	LocalPath string    // непотоковый: ядро стейджит, затем Put() целиком
}

// EstimateSize — оценка для pre-flight (§8.3 мастера).
type EstimateSize struct {
	StagingBytes int64 // место на источнике под temp; 0 если потоковый
	FinalBytes   int64 // итог на назначении
}

// RestoreEvidence — сырьё для классификации события восстановления.
// Тип определяет ЯДРО (инв. 19): стратегия не знает, сам ли Архикон это делал.
type RestoreEvidence struct {
	ActualCoordinate   string
	LineageOnTarget    string // родословная целевой базы ПОСЛЕ восстановления
	ForeignRestoreSeen bool
}

// ArtifactSource — как ядро отдаёт артефакт стратегии: потоком либо путём
// (если манифест требует файл — ядро стейджит из Fetch в temp).
type ArtifactSource struct {
	Reader    io.Reader
	LocalPath string
}

// Результаты probe/produce и сигнал стороннего restore.
const (
	ProbeOK         = "OK"
	ProbeDegraded   = "DEGRADED"
	ProbeImpossible = "IMPOSSIBLE"
)

type ProbeResult struct {
	Status  string // ProbeOK | ProbeDegraded | ProbeImpossible
	Reasons []string
}

type ProduceResult struct {
	BytesWritten int64
	Hash         string
}

// SnapFacts — как снята копия с точки зрения целостности (v1.40).
//
// Для файловых баз 1С «тихий» снимок недостижим: писателя VSS у платформы нет,
// поэтому снимок тома всегда crash-consistent — данные согласованы на уровне
// файловой системы, но база в момент снимка могла быть в середине записи.
// Продукт обязан говорить это вслух: в meta.yml точки, при восстановлении и в
// документации, а не оставлять оператора догадываться.
type SnapFacts struct {
	// Mode — crash-consistent (снимок тома) или file-copy.
	Mode string
	// Paused — запись 1С останавливали на время снимка (сейчас не бывает).
	Paused bool
	// InUse — база в момент снимка была открыта: 1С держала файл.
	// Это не ошибка, а факт: после восстановления возможна реиндексация.
	InUse bool
}

// SnapshotReporter — необязательное дополнение стратегии: рассказать, как снят
// последний артефакт. Ядро спрашивает после Produce и пишет факты в meta.yml.
type SnapshotReporter interface {
	SnapshotFacts() SnapFacts
}

type RestoreSignal struct {
	Detected bool
	At       string
	Source   string
}

// ConnectionInfo — координаты подключения. Creds приходят из S_Secrets,
// расшифрованными ядром; стратегия их не хранит.
type ConnectionInfo struct {
	Conn1C string
	ConnDB string
	Creds  []byte
}

// Режимы восстановления. API не запустит overwrite без явного флага.
const (
	ModeSafeNewInstance      = "SAFE_NEW_INSTANCE"
	ModeDestructiveOverwrite = "DESTRUCTIVE_OVERWRITE"
)

// MethodStrategy — контракт реализации метода бэкапа (§8.2 мастера).
// Всегда полная копия (инв. 3), всегда на живой базе (инв. 17).
type MethodStrategy interface {
	Manifest() MethodManifest

	// Свежая проверка достижимости и прав перед задачей.
	Probe(ctx context.Context, conn ConnectionInfo) (ProbeResult, error)
	Estimate(ctx context.Context, conn ConnectionInfo) (EstimateSize, error)

	// Снять полную копию в поток или путь, данный ядром.
	Produce(ctx context.Context, conn ConnectionInfo, target ProduceTarget) (ProduceResult, error)

	// Deep-проверка восстановимости. Артефакт даёт ядро; в хранилище стратегия
	// не ходит. Координата нужна потому, что проверку выполняет СУБД, а не файл
	// сам по себе: RESTORE VERIFYONLY — команда сервера, и знает, к какому
	// серверу идти, только ядро.
	ValidateRestorability(ctx context.Context, conn ConnectionInfo, artifact ArtifactSource) (bool, error)

	// Одношаговый restore (цепочек нет). Возвращает сырьё, не тип события.
	// conn — координата ЦЕЛИ восстановления, она же может отличаться от исходной.
	Restore(ctx context.Context, conn ConnectionInfo, artifact ArtifactSource, target string, mode string) (RestoreEvidence, error)

	// Зовутся и из цикла скана, не только из backup/restore.
	ReadLineage(ctx context.Context, conn ConnectionInfo) (string, error)
	ReadRestoreSignal(ctx context.Context, conn ConnectionInfo) (RestoreSignal, error)

	// Ядро вызывает ВСЕГДА, включая аварийный путь (инв. 23).
	Cleanup(ctx context.Context, tempPath string) error
}

// ArtifactPlacer — необязательное дополнение стратегии, которой артефакт нужен
// файлом в определённом месте (design-doc §4.1, v1.3).
//
// RESTORE VERIFYONLY и RESTORE DATABASE читает сам SQL Server, и файл должен
// лежать там, куда тот дотягивается, — в staging стратегии, а не в staging
// ядра. Стратегия называет каталог (как его видит Архикон); ядро кладёт туда
// сматериализованный артефакт и убирает его после. Транспорт по-прежнему
// знает только ядро (инв. 24): стратегия говорит «где», а не «откуда».
type ArtifactPlacer interface {
	ArtifactDir(ctx context.Context, conn ConnectionInfo) (string, error)
}
