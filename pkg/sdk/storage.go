package sdk

import (
	"context"
	"io"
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
