// Package s3 — плагин-назначение S3 (AWS S3 и совместимые: Garage, MinIO,
// Яндекс Object Storage и т.п.).
//
// Основание: archikon.md §9.1–9.2, design-doc §4.2, §0.1 (v1.5).
//
// Ключ для плагина непрозрачен (инв. 24): плагин лишь приписывает к нему
// префикс назначения и следит, чтобы ключ был в канонической форме.
package s3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/archikon/archikon/pkg/sdk"
)

// Config — описание назначения в R_Destinations.connection_endpoint.
// Секретов здесь нет: ключи доступа — в S_Secrets, приходят в каждый вызов.
type Config struct {
	Endpoint string `json:"endpoint"` // https://s3.example.ru
	Bucket   string `json:"bucket"`
	Region   string `json:"region,omitempty"` // пусто — спросить у хранилища
	Prefix   string `json:"prefix,omitempty"` // общий префикс всех ключей назначения
	// PathStyle — адресовать бакет путём (`/bucket/key`), а не поддоменом.
	// Совместимые хранилища (Garage, MinIO) обычно понимают только путь.
	PathStyle *bool `json:"path_style,omitempty"`
	// QuotaBytes — квота бакета, если она есть. Узнать место через S3 API
	// нельзя; без квоты pre-flight считает место неограниченным.
	QuotaBytes int64 `json:"quota_bytes,omitempty"`
	// PartSizeMB — размер части multipart-загрузки; по умолчанию 16 МБ.
	PartSizeMB int64 `json:"part_size_mb,omitempty"`
	// LockMode — режим Object Lock: COMPLIANCE (никто, включая админа, не удалит
	// до срока) или GOVERNANCE (снимается с правом bypass). Пусто — блокировки нет.
	LockMode string `json:"lock_mode,omitempty"`
	// LockDays — на сколько дней блокируется каждый объект. Обязателен вместе с
	// LockMode: блокировка без срока ничего не защищает.
	LockDays int `json:"lock_days,omitempty"`
}

// Credentials — ключ доступа из S_Secrets.
type Credentials struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

// Ошибки плагина.
var (
	ErrInvalidKey = errors.New("недопустимый ключ артефакта")
	ErrExists     = errors.New("ключ уже существует")
	ErrNotFound   = errors.New("ключ не найден")
	ErrNoCreds    = errors.New("не заданы ключи доступа S3")
)

// Plugin — назначение в бакете S3.
type Plugin struct {
	cfg      Config
	host     string
	secure   bool
	prefix   string
	partSize uint64
}

var _ sdk.StoragePlugin = (*Plugin)(nil)

// New поднимает плагин по описанию назначения. В сеть не ходит: доступность
// и ключи проверятся первым же вызовом.
func New(raw json.RawMessage) (*Plugin, error) {
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("разобрать описание назначения S3: %w", err)
	}
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("для назначения S3 нужны endpoint и bucket")
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("endpoint S3 %q — не адрес вида https://host", cfg.Endpoint)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("endpoint S3 %q: схема должна быть https или http", cfg.Endpoint)
	}
	prefix := strings.Trim(cfg.Prefix, "/")
	if prefix != "" {
		if err := checkKey(prefix); err != nil {
			return nil, fmt.Errorf("префикс назначения: %w", err)
		}
		prefix += "/"
	}
	if err := checkLock(cfg.LockMode, cfg.LockDays); err != nil {
		return nil, err
	}
	partSize := cfg.PartSizeMB
	if partSize <= 0 {
		partSize = 16
	}
	if partSize < 5 {
		return nil, errors.New("часть multipart-загрузки S3 не может быть меньше 5 МБ")
	}
	return &Plugin{
		cfg: cfg, host: u.Host, secure: u.Scheme == "https",
		prefix: prefix, partSize: uint64(partSize) << 20,
	}, nil
}

func (p *Plugin) Manifest() sdk.StorageManifest {
	return sdk.StorageManifest{
		PluginType:        sdk.StorageS3,
		SupportsStreaming: true, // multipart: размер заранее знать не нужно
		// Immutable — только если оператор задал блокировку. Это обещание
		// конфигурации («каждый объект пишется с Object Lock»), а не вера на
		// слово: факт проверяется пробой (ProbeImmutability) при создании и
		// проверке доступа, а запись без поддержки lock на бакете падает
		// с понятной ошибкой — молча «immutable» не бывает.
		IsImmutable:       p.cfg.LockMode != "",
		ServerSideEncrypt: false,
		// Незавершённый multipart объекта не создаёт — оборванная заливка
		// не оставит под ключом обрубок. Докачку частей не реализуем.
		SupportsResume:    false,
		SupportsRangeRead: true,
	}
}

func (p *Plugin) client(raw []byte) (*minio.Client, error) {
	if len(raw) == 0 {
		return nil, ErrNoCreds
	}
	var creds Credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		// Без содержимого: ключ не должен утечь в лог.
		return nil, errors.New("не удалось разобрать ключи доступа S3")
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return nil, ErrNoCreds
	}
	lookup := minio.BucketLookupAuto
	if p.cfg.PathStyle == nil || *p.cfg.PathStyle {
		lookup = minio.BucketLookupPath
	}
	c, err := minio.New(p.host, &minio.Options{
		Creds:        credentials.NewStaticV4(creds.AccessKeyID, creds.SecretAccessKey, ""),
		Secure:       p.secure,
		Region:       p.cfg.Region,
		BucketLookup: lookup,
	})
	if err != nil {
		return nil, fmt.Errorf("клиент S3 для %s: %w", p.host, err)
	}
	return c, nil
}

// Put пишет артефакт. Перезапись запрещена (naming §4): существующий ключ —
// ретрай или баг, и молча затирать его нельзя.
//
// Проверка «ключа нет» и загрузка — два запроса: между ними ключ мог
// появиться. Ключ привязан к point_id, и две задачи с одной точкой ядро не
// запускает (инв. 22), так что окно — теоретическое.
func (p *Plugin) Put(ctx context.Context, key string, r io.Reader, creds []byte) (int64, error) {
	full, err := p.objectKey(key)
	if err != nil {
		return 0, err
	}
	c, err := p.client(creds)
	if err != nil {
		return 0, err
	}
	if _, err := c.StatObject(ctx, p.cfg.Bucket, full, minio.StatObjectOptions{}); err == nil {
		return 0, fmt.Errorf("%w: %s", ErrExists, key)
	} else if !isNotFound(err) {
		return 0, fmt.Errorf("проверить ключ %s: %w", key, err)
	}

	opts := minio.PutObjectOptions{
		PartSize:    p.partSize,
		ContentType: "application/octet-stream",
	}
	if p.cfg.LockMode != "" {
		mode := minio.Compliance
		if p.cfg.LockMode == lockGovernance {
			mode = minio.Governance
		}
		opts.Mode = mode
		opts.RetainUntilDate = time.Now().UTC().AddDate(0, 0, p.cfg.LockDays)
	}
	info, err := c.PutObject(ctx, p.cfg.Bucket, full, r, -1, opts)
	if err != nil {
		if p.cfg.LockMode != "" && looksLikeLockRejection(err) {
			return 0, fmt.Errorf("хранилище не приняло блокировку %s на %d дн. — включите Object Lock на бакете (только при создании бакета): %w",
				p.cfg.LockMode, p.cfg.LockDays, err)
		}
		return 0, fmt.Errorf("записать %s: %w", key, err)
	}
	return info.Size, nil
}

func (p *Plugin) Fetch(ctx context.Context, key string, creds []byte) (io.ReadCloser, error) {
	return p.get(ctx, key, creds, minio.GetObjectOptions{})
}

// FetchRange читает кусок [offset, offset+length).
func (p *Plugin) FetchRange(ctx context.Context, key string, offset, length int64, creds []byte) (io.ReadCloser, error) {
	if offset < 0 || length <= 0 {
		return nil, fmt.Errorf("%w: смещение %d длина %d", ErrInvalidKey, offset, length)
	}
	opts := minio.GetObjectOptions{}
	if err := opts.SetRange(offset, offset+length-1); err != nil {
		return nil, fmt.Errorf("диапазон %d+%d: %w", offset, length, err)
	}
	return p.get(ctx, key, creds, opts)
}

func (p *Plugin) get(ctx context.Context, key string, creds []byte, opts minio.GetObjectOptions) (io.ReadCloser, error) {
	full, err := p.objectKey(key)
	if err != nil {
		return nil, err
	}
	c, err := p.client(creds)
	if err != nil {
		return nil, err
	}
	obj, err := c.GetObject(ctx, p.cfg.Bucket, full, opts)
	if err != nil {
		return nil, fmt.Errorf("открыть %s: %w", key, err)
	}
	// GetObject ленив: отсутствие ключа всплыло бы только на первом чтении.
	// Ядру нужно знать сразу — «артефакта нет» и «оборвалось чтение» для него
	// разные вещи.
	if _, err := obj.Stat(); err != nil {
		_ = obj.Close()
		if isNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, fmt.Errorf("открыть %s: %w", key, err)
	}
	return obj, nil
}

// List перечисляет ключи по лексикографическому префиксу — без префикса
// назначения: ядро о нём не знает.
func (p *Plugin) List(ctx context.Context, prefix string, creds []byte) ([]string, error) {
	c, err := p.client(creds)
	if err != nil {
		return nil, err
	}
	var out []string
	for obj := range c.ListObjects(ctx, p.cfg.Bucket, minio.ListObjectsOptions{
		Prefix: p.prefix + prefix, Recursive: true,
	}) {
		if obj.Err != nil {
			return nil, fmt.Errorf("перечислить ключи по префиксу %q: %w", prefix, obj.Err)
		}
		out = append(out, strings.TrimPrefix(obj.Key, p.prefix))
	}
	sort.Strings(out)
	return out, nil
}

// Delete удаляет артефакт. Ядро зовёт его только на не-immutable назначениях.
// Ключа уже нет — цель достигнута (S3 так и отвечает).
func (p *Plugin) Delete(ctx context.Context, key string, creds []byte) error {
	full, err := p.objectKey(key)
	if err != nil {
		return err
	}
	c, err := p.client(creds)
	if err != nil {
		return err
	}
	if err := c.RemoveObject(ctx, p.cfg.Bucket, full, minio.RemoveObjectOptions{}); err != nil && !isNotFound(err) {
		return fmt.Errorf("удалить %s: %w", key, err)
	}
	return nil
}

// CheckIntegrity — shallow: объект на месте и того же размера (инв. 21:
// восстановимость этим не доказывается).
func (p *Plugin) CheckIntegrity(ctx context.Context, key string, expectedSize int64, creds []byte) (bool, error) {
	full, err := p.objectKey(key)
	if err != nil {
		return false, err
	}
	c, err := p.client(creds)
	if err != nil {
		return false, err
	}
	info, err := c.StatObject(ctx, p.cfg.Bucket, full, minio.StatObjectOptions{})
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("проверить %s: %w", key, err)
	}
	return info.Size == expectedSize, nil
}

// CheckQuota — место в бакете. S3 API квот не сообщает. Задана квота —
// свободно = квота минус занятое (сумма объектов бакета); не задана —
// хранилище для Архикона неограниченно, и pre-flight по месту не откажет.
// Заодно это проверка доступа: ключи и бакет проверяются здесь, до заливки.
func (p *Plugin) CheckQuota(ctx context.Context, creds []byte) (free, total int64, err error) {
	c, err := p.client(creds)
	if err != nil {
		return 0, 0, err
	}
	exists, err := c.BucketExists(ctx, p.cfg.Bucket)
	if err != nil {
		return 0, 0, fmt.Errorf("проверить бакет %s: %w", p.cfg.Bucket, err)
	}
	if !exists {
		return 0, 0, fmt.Errorf("бакета %s нет", p.cfg.Bucket)
	}
	if p.cfg.QuotaBytes <= 0 {
		return math.MaxInt64, 0, nil
	}
	var used int64
	for obj := range c.ListObjects(ctx, p.cfg.Bucket, minio.ListObjectsOptions{Recursive: true}) {
		if obj.Err != nil {
			return 0, 0, fmt.Errorf("посчитать занятое в бакете %s: %w", p.cfg.Bucket, obj.Err)
		}
		used += obj.Size
	}
	free = p.cfg.QuotaBytes - used
	if free < 0 {
		free = 0
	}
	return free, p.cfg.QuotaBytes, nil
}

// objectKey — ключ объекта: префикс назначения плюс ключ ядра в канонической
// форме. Ключ не нормализуем, а отвергаем: переписав его молча, плагин положил
// бы артефакт не туда, где его записал в каталоге ядро.
func (p *Plugin) objectKey(key string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	return p.prefix + key, nil
}

func checkKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: пустой", ErrInvalidKey)
	}
	if strings.ContainsAny(key, "\x00\\") {
		return fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	if key != path.Clean(key) || strings.HasPrefix(key, "/") || key == ".." || strings.HasPrefix(key, "../") {
		return fmt.Errorf("%w: %q не в канонической форме", ErrInvalidKey, key)
	}
	return nil
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	switch minio.ToErrorResponse(err).Code {
	case "NoSuchKey", "NotFound", "NoSuchObject":
		return true
	}
	return false
}
