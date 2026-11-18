package sdk

import (
	"context"
	"io"
	"time"
)

// Типы плагинов-назначений MVP.
const (
	StorageLocal      = "local"
	StorageS3         = "s3"
	StorageSFTP       = "sftp"
	StorageFTP        = "ftp"
	StorageYandexDisk = "yandex_disk"
)

// StorageManifest — честно объявленные возможности назначения.
// По ним ядро решает: стейджить или лить потоком, удалять или довериться WORM,
// докачивать или ретраить под новым ключом (§9.2 мастера).
type StorageManifest struct {
	PluginType        string `json:"plugin_type"`
	SupportsStreaming bool   `json:"supports_streaming"`
	// IsImmutable означает гарантированную невозможность удаления, включая
	// злоумышленника с кредами. Versioning без lock — это НЕ immutable.
	IsImmutable       bool `json:"is_immutable"`
	ServerSideEncrypt bool `json:"server_side_encrypt"` // ДОПОЛНИТЕЛЬНО к нашему envelope, не вместо
	SupportsResume    bool `json:"supports_resume"`
	SupportsRangeRead bool `json:"supports_range_read"`
}

// StoragePlugin — контракт назначения (§9.1 мастера).
// Ключ для плагина непрозрачен: строка, семантику задаёт ядро.
type StoragePlugin interface {
	Manifest() StorageManifest

	Put(ctx context.Context, key string, r io.Reader, creds []byte) (int64, error)
	Fetch(ctx context.Context, key string, creds []byte) (io.ReadCloser, error)
	FetchRange(ctx context.Context, key string, offset, length int64, creds []byte) (io.ReadCloser, error)
	List(ctx context.Context, prefix string, creds []byte) ([]string, error)

	// Ядро НЕ зовёт при IsImmutable — retention там обеспечивает хранилище.
	Delete(ctx context.Context, key string, creds []byte) error

	// Shallow: наличие + размер + ETag, без хеша.
	// Восстановимость — дело стратегии (ValidateRestorability, инв. 21).
	CheckIntegrity(ctx context.Context, key string, expectedSize int64, creds []byte) (bool, error)

	CheckQuota(ctx context.Context, creds []byte) (free, total int64, err error)
}

// ImmutabilityProbe — что хранилище реально говорит про незменяемость.
// IsImmutable в манифесте — обещание конфигурации («мы ставим блокировку»),
// а это — проверка факта: включён ли Object Lock на бакете и в каком режиме.
type ImmutabilityProbe struct {
	Supported bool   `json:"supported"`
	Mode      string `json:"mode,omitempty"`   // COMPLIANCE | GOVERNANCE
	Days      int    `json:"days,omitempty"`   // срок по умолчанию на бакете
	Reason    string `json:"reason,omitempty"` // почему нет: словами для оператора
}

// ImmutabilityProber — необязательное дополнение назначения: спросить хранилище,
// сможет ли оно не дать удалить объект. Ядро зовёт его при проверке доступа и
// при создании назначения с блокировкой — чтобы «immutable» не осталось на бумаге.
type ImmutabilityProber interface {
	ProbeImmutability(ctx context.Context, creds []byte) (ImmutabilityProbe, error)
}

// LockReporter — необязательное дополнение: назначение сообщает, с каким
// сроком оно запирает объекты. Нужно, чтобы meta.yml точки говорил правду
// («immutable, до такого-то числа»), а не повторял настройку словами.
type LockReporter interface {
	LockInfo(now time.Time) (mode string, until time.Time, ok bool)
}

// PartialSweeper — необязательное дополнение плагина, который пишет через
// временное имя (*.part-*) и переименование (v1.22). Временный файл, брошенный
// упавшим процессом, никто не видит (List его прячет) и никто не удаляет —
// он только занимает место.
//
// Ядро зовёт SweepPartials под префиксом, в котором в этот момент заведомо
// никто не пишет: каталог базы в начале её задачи (инв. 22 — одна активная
// задача на источник), каталог самобэкапа в начале самобэкапа. Поэтому любой
// временный файл под префиксом — брошенный. Готовые артефакты не трогаются.
type PartialSweeper interface {
	SweepPartials(ctx context.Context, prefix string, creds []byte) (removed int, err error)
}
