package s3

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/archikon/archikon/pkg/sdk"
)

// Режимы Object Lock, как их понимает S3 и MinIO.
const (
	lockCompliance = "COMPLIANCE"
	lockGovernance = "GOVERNANCE"

	// maxLockDays — потолок срока: 10 лет. Больше в природе не встречается, а
	// опечатка в лишний ноль иначе превратилась бы в вечную блокировку.
	maxLockDays = 3650
)

// checkLock проверяет пару «режим + срок»: они живут вместе или не живут вовсе.
func checkLock(mode string, days int) error {
	mode = strings.ToUpper(strings.TrimSpace(mode))
	switch mode {
	case "":
		if days != 0 {
			return errors.New("задан срок блокировки без режима: укажите lock_mode COMPLIANCE или GOVERNANCE")
		}
		return nil
	case lockCompliance, lockGovernance:
	default:
		return fmt.Errorf("режим блокировки %q: допустимы COMPLIANCE или GOVERNANCE", mode)
	}
	switch {
	case days <= 0:
		return errors.New("режим блокировки без срока ничего не защищает: задайте lock_days")
	case days > maxLockDays:
		return fmt.Errorf("срок блокировки %d дн. больше допустимых %d", days, maxLockDays)
	}
	return nil
}

// looksLikeLockRejection — хранилище отказало именно из-за блокировки, а не из-за
// сети или ключей. Тогда оператору нужен не текст S3, а действие.
func looksLikeLockRejection(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, hint := range []string{
		"object lock", "objectlock", "x-amz-object-lock", "retention",
		"invalidrequest", "invalidargument", "notsupported", "notimplemented",
	} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

// LockInfo — с каким режимом и до какого числа плагин запирает объект.
// Нужен ядру для meta.yml: «immutable до срока» вместо «immutable вообще».
func (p *Plugin) LockInfo(now time.Time) (string, time.Time, bool) {
	if p.cfg.LockMode == "" || p.cfg.LockDays <= 0 {
		return "", time.Time{}, false
	}
	return p.cfg.LockMode, now.UTC().AddDate(0, 0, p.cfg.LockDays), true
}

// ProbeImmutability спрашивает у хранилища, включён ли Object Lock на бакете.
//
// Это не «умеет ли S3», а «включено ли у нас»: MinIO и AWS разрешают Object Lock
// только при создании бакета, поэтому бакет без него нужно пересоздать, а не
// «включить галочку». Без этой проверки слово immutable осталось бы обещанием.
func (p *Plugin) ProbeImmutability(ctx context.Context, creds []byte) (sdk.ImmutabilityProbe, error) {
	c, err := p.client(creds)
	if err != nil {
		return sdk.ImmutabilityProbe{}, err
	}
	// Versioning обязателен для lock: без версий блокировать нечего.
	versioning, verErr := c.GetBucketVersioning(ctx, p.cfg.Bucket)
	lockEnabled, mode, validity, unit, lockErr := c.GetObjectLockConfig(ctx, p.cfg.Bucket)

	probe := sdk.ImmutabilityProbe{}
	switch {
	case lockErr != nil && isNoLockConfigured(lockErr):
		probe.Reason = "на бакете не включён Object Lock: MinIO и S3 включают его только при создании бакета"
	case lockErr != nil:
		// Сеть, ключи, чужая ошибка — не утверждаем ни «есть», ни «нет».
		return probe, fmt.Errorf("спросить Object Lock у бакета: %w", lockErr)
	default:
		probe.Supported = strings.EqualFold(lockEnabled, "Enabled")
		if mode != nil {
			probe.Mode = string(*mode)
		}
		if validity != nil {
			probe.Days = int(*validity)
			if unit != nil && strings.EqualFold(string(*unit), "Years") {
				probe.Days *= 365
			}
		}
		if !probe.Supported {
			probe.Reason = "Object Lock на бакете не включён"
		}
	}
	if verErr == nil && !strings.EqualFold(versioning.Status, "Enabled") {
		// Lock без версий технически невозможен; если хранилище так отвечает —
		// не верим ни одному из двух ответов.
		probe.Supported = false
		if probe.Reason == "" {
			probe.Reason = "на бакете не включено версионирование объектов"
		}
	}
	return probe, nil
}

// isNoLockConfigured — хранилище ответило «конфигурации блокировки нет» (это не сбой).
func isNoLockConfigured(err error) bool {
	if err == nil {
		return false
	}
	resp := minio.ToErrorResponse(err)
	switch resp.Code {
	case "ObjectLockConfigurationNotFoundError", "NoSuchObjectLockConfiguration",
		"NoSuchBucket", "InvalidBucketState":
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "object lock configuration does not exist") ||
		strings.Contains(msg, "objectlockconfigurationnotfound")
}
