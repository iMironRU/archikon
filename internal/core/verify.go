package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/pkg/sdk"
)

// PointKeys — то, что проверке нужно от связки ключей.
type PointKeys interface {
	PointDEK(ctx context.Context, pointID string) ([]byte, error)
}

// VerifiablePoint — точка глазами цикла проверки.
type VerifiablePoint struct {
	ID            string
	SourceRef     string
	Engine        string
	MethodClass   string
	DestinationID string
	Key           string
	Size          int64
	Hash          string
	TrustStatus   string
	Encrypted     bool

	// State и MetaWritten — проверять имеет смысл только живую и дописанную
	// точку (инв. 4).
	State       string
	MetaWritten bool
}

// Verifier — цикл проверки: дёшево и часто shallow, дорого и выборочно deep.
type Verifier struct {
	DB           *sql.DB
	Destinations Destinations
	Keys         PointKeys
	Methods      MethodResolver
	Connections  ConnectionResolver
	StagingDir   string

	// Lane — полоса задач, общая с Scheduler.Lane (v1.9): deep-проверка читает
	// артефакт целиком и делит с копиями канал и staging.
	Lane *sync.Mutex

	Now func() time.Time
}

const (
	TrustConfirmed   = "CONFIRMED"
	TrustUnconfirmed = "UNCONFIRMED"
)

// ErrArtifactMissing — артефакта нет там, где каталог его обещал.
var ErrArtifactMissing = errors.New("артефакт отсутствует на назначении")

// VerifyReport — итог прохода.
type VerifyReport struct {
	Checked   []string
	Confirmed []string
	Regressed []string // были подтверждены и перестали — это громко
	Failures  map[string]error
}

// CheckIntegrity — shallow-проверка: артефакт на месте и того же размера.
//
// Восстановимость этим не доказывается (инв. 21), поэтому подтверждать точку
// она не может. А вот снять подтверждение — обязана: если файл пропал,
// обещать восстановление из него нельзя ни секунды.
func (v *Verifier) CheckIntegrity(ctx context.Context, point VerifiablePoint) (bool, error) {
	storage, creds, err := v.Destinations.For(ctx, point.DestinationID)
	if err != nil {
		return false, err
	}

	ok, err := storage.CheckIntegrity(ctx, point.Key, point.Size, creds)
	if err != nil {
		return false, fmt.Errorf("проверить артефакт точки %s: %w", point.ID, err)
	}
	if _, err := v.DB.ExecContext(ctx,
		`UPDATE R_RecoveryPoints SET last_integrity_check_at = ? WHERE id = ?`,
		v.now(), point.ID); err != nil {
		return false, fmt.Errorf("отметить проверку точки %s: %w", point.ID, err)
	}

	if !ok {
		if err := v.demote(ctx, point, ErrArtifactMissing); err != nil {
			return false, err
		}
	}
	return ok, nil
}

// ValidateRestorability — deep-проверка: артефакт читается целиком, сходится
// хеш, и стратегия подтверждает, что из него можно восстановиться.
//
// Проверка обратима в обе стороны (инв. 21). Провал у ранее подтверждённой
// точки — операционный алерт высокого приоритета: единственная рабочая копия
// могла перестать быть рабочей, и узнать об этом в момент аварии поздно.
func (v *Verifier) ValidateRestorability(ctx context.Context, point VerifiablePoint) (bool, error) {
	method, _, err := v.Methods(point.Engine, point.MethodClass)
	if err != nil {
		return false, err
	}
	conn, err := v.Connections(ctx, ProtectedSource{NativeID: point.SourceRef, Engine: point.Engine})
	if err != nil {
		return false, err
	}

	dir, err := artifactDir(ctx, method, conn, v.StagingDir, method.Manifest().VerifyRequiresFile)
	if err != nil {
		// Не узнали, куда класть копию (сервер недоступен, staging не задан) —
		// это сбой вызова, а не приговор копии.
		return false, fmt.Errorf("проверить восстановимость точки %s: %w", point.ID, err)
	}
	artifact, finish, cleanup, err := v.materialize(ctx, point, method.Manifest().VerifyRequiresFile, dir, nil)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		if failErr := v.demote(ctx, point, err); failErr != nil {
			return false, failErr
		}
		return false, nil
	}

	ok, err := method.ValidateRestorability(ctx, conn, artifact)

	// Потоковый режим: стратегия прочитала сколько ей нужно, ядро дочитывает
	// остальное и сверяет хеш. Порча артефакта — приговор копии независимо от
	// ответа стратегии: подтверждать то, что разошлось с каталогом, нельзя.
	if finish != nil {
		if integrityErr := finish(); integrityErr != nil {
			if failErr := v.demote(ctx, point, integrityErr); failErr != nil {
				return false, failErr
			}
			return false, nil
		}
	}

	if err != nil {
		// Ошибка вызова — это не приговор копии: СУБД могла быть недоступна.
		// Статус доверия не трогаем, чтобы не ронять витрину из-за сети.
		return false, fmt.Errorf("проверить восстановимость точки %s: %w", point.ID, err)
	}

	if _, err := v.DB.ExecContext(ctx,
		`UPDATE R_RecoveryPoints SET last_deep_verify_at = ? WHERE id = ?`,
		v.now(), point.ID); err != nil {
		return false, fmt.Errorf("отметить проверку точки %s: %w", point.ID, err)
	}

	if !ok {
		if err := v.demote(ctx, point, errors.New("стратегия не подтвердила восстановимость")); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, v.promote(ctx, point)
}

// ErrArtifactCorrupted — артефакт на назначении разошёлся с каталогом: хеш не
// сходится или поток не проходит проверку подлинности.
var ErrArtifactCorrupted = errors.New("артефакт испорчен")

// materialize достаёт артефакт с назначения: сверяет хеш, снимает шифрование и,
// если стратегии нужен файл, кладёт расшифрованное во временный путь.
//
// Хеш считается по тому, что лежит на назначении, — то есть по шифротексту:
// именно его писала задача, и именно его порчу надо ловить.
//
// В потоковом режиме сверить хеш до отдачи нельзя — поток ещё не прочитан.
// Тогда возвращается finish: после стратегии ядро зовёт его, он дочитывает
// остаток и сверяет хеш. В файловом режиме finish == nil — хеш уже сверен.
func (v *Verifier) materialize(
	ctx context.Context, point VerifiablePoint, needFile bool, dir string, meter *Meter,
) (artifact sdk.ArtifactSource, finish func() error, cleanup func(), err error) {
	storage, creds, err := v.Destinations.For(ctx, point.DestinationID)
	if err != nil {
		return sdk.ArtifactSource{}, nil, nil, err
	}

	body, err := storage.Fetch(ctx, point.Key, creds)
	if err != nil {
		return sdk.ArtifactSource{}, nil, nil, fmt.Errorf("%w: %s", ErrArtifactMissing, point.Key)
	}
	closeBody := func() { _ = body.Close() }
	cleanup = closeBody

	hasher := sha256.New()
	// Счётчик — на сырых байтах из хранилища: сравнивается с размером точки.
	var plain io.Reader = io.TeeReader(meter.Reader(body), hasher)
	if point.Encrypted {
		dek, err := v.Keys.PointDEK(ctx, point.ID)
		if err != nil {
			return sdk.ArtifactSource{}, nil, cleanup, err
		}
		if plain, err = crypto.OpenReader(plain, dek); err != nil {
			return sdk.ArtifactSource{}, nil, cleanup, fmt.Errorf("расшифровать точку %s: %w", point.ID, err)
		}
	}

	checkHash := func() error {
		if got := hex.EncodeToString(hasher.Sum(nil)); got != point.Hash {
			return fmt.Errorf("%w: хеш точки %s разошёлся: в каталоге %s, на назначении %s",
				ErrArtifactCorrupted, point.ID, point.Hash, got)
		}
		return nil
	}

	if !needFile {
		finish = func() error {
			// Подменённый чанк не расшифруется, оборванный поток не закончится
			// финальным чанком — и то и другое всплывёт здесь ошибкой чтения.
			if _, err := io.Copy(io.Discard, plain); err != nil {
				return fmt.Errorf("%w: дочитать точку %s: %v", ErrArtifactCorrupted, point.ID, err)
			}
			return checkHash()
		}
		return sdk.ArtifactSource{Reader: plain}, finish, cleanup, nil
	}

	if err := os.MkdirAll(dir, 0o750); err != nil {
		return sdk.ArtifactSource{}, nil, cleanup, fmt.Errorf("создать каталог staging: %w", err)
	}
	tempPath := filepath.Join(dir, verifyTempPrefix+point.ID+verifyTempExt)
	file, err := os.OpenFile(tempPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return sdk.ArtifactSource{}, nil, cleanup, fmt.Errorf("создать временный файл проверки: %w", err)
	}
	staged := func() {
		closeBody()
		_ = os.Remove(tempPath)
	}

	if _, err := io.Copy(file, plain); err != nil {
		_ = file.Close()
		return sdk.ArtifactSource{}, nil, staged, fmt.Errorf("прочитать артефакт точки %s: %w", point.ID, err)
	}
	if err := file.Close(); err != nil {
		return sdk.ArtifactSource{}, nil, staged, fmt.Errorf("закрыть временный файл проверки: %w", err)
	}

	// Артефакт прочитан целиком — теперь хеш можно сверить.
	if err := checkHash(); err != nil {
		return sdk.ArtifactSource{}, nil, staged, err
	}
	return sdk.ArtifactSource{LocalPath: tempPath}, nil, staged, nil
}

func (v *Verifier) promote(ctx context.Context, point VerifiablePoint) error {
	if point.TrustStatus == TrustConfirmed {
		return nil
	}
	if _, err := v.DB.ExecContext(ctx,
		`UPDATE R_RecoveryPoints SET trust_status = ? WHERE id = ?`, TrustConfirmed, point.ID); err != nil {
		return fmt.Errorf("подтвердить точку %s: %w", point.ID, err)
	}
	return nil
}

// demote снимает подтверждение. Регрессия — отдельный, более громкий случай:
// точка уже числилась рабочей, кто-то на неё рассчитывал.
func (v *Verifier) demote(ctx context.Context, point VerifiablePoint, reason error) error {
	if _, err := v.DB.ExecContext(ctx,
		`UPDATE R_RecoveryPoints SET trust_status = ? WHERE id = ?`, TrustUnconfirmed, point.ID); err != nil {
		return fmt.Errorf("снять подтверждение с точки %s: %w", point.ID, err)
	}

	alert := Alert{
		Class:    sdk.ClassOperational,
		Type:     AlertIntegrityFailed,
		Severity: sdk.SeverityHigh,
		SourceID: point.SourceRef,
		Payload: map[string]any{
			"точка":   point.ID,
			"ключ":    point.Key,
			"причина": reason.Error(),
		},
	}
	if point.TrustStatus == TrustConfirmed {
		alert.Type = AlertVerifyRegression
		alert.Payload["было"] = TrustConfirmed
	}
	return Raise(ctx, v.DB, alert)
}

// Pass — проход проверки по расписанию.
//
// Deep гоняется выборочно: полные копии в сотни гигабайт нельзя перечитывать
// целиком каждую ночь (§10.7). Порядок — от самых давно не проверявшихся,
// ограничение сверху — сколько успеем за окно.
func (v *Verifier) Pass(ctx context.Context, deepAfter time.Duration, limit int) (VerifyReport, error) {
	report := VerifyReport{Failures: map[string]error{}}

	points, err := v.dueForDeepVerify(ctx, deepAfter, limit)
	if err != nil {
		return report, err
	}

	for _, due := range points {
		report.Checked = append(report.Checked, due.ID)

		point, ok, err := v.VerifyNow(ctx, due.ID)
		if errors.Is(err, ErrPointNotVerifiable) {
			// Пока ждали полосу, точку успели вычистить — проверять нечего.
			continue
		}
		if err != nil {
			report.Failures[due.ID] = err
			continue
		}
		if ok {
			report.Confirmed = append(report.Confirmed, due.ID)
			continue
		}
		if point.TrustStatus == TrustConfirmed {
			report.Regressed = append(report.Regressed, due.ID)
		}
	}
	return report, nil
}

// ErrPointNotFound — точки нет в каталоге.
var ErrPointNotFound = errors.New("точка не найдена")

// ErrPointNotVerifiable — проверять нечего: артефакт вычищен или meta.yml
// не дописан (такая точка и так не в каталоге, инв. 4).
var ErrPointNotVerifiable = errors.New("точку нельзя проверить")

// VerifyNow проверяет одну точку: сначала shallow, затем deep. Занимает
// полосу задач и перечитывает точку уже в ней — пока ждали, её могли
// проверить или вычистить. Возвращает точку такой, какой она была до
// проверки: по её trust_status видно, была ли это регрессия.
//
// Это и шаг прохода по расписанию, и «проверить сейчас» оператора (v1.9).
func (v *Verifier) VerifyNow(ctx context.Context, pointID string) (VerifiablePoint, bool, error) {
	unlock, err := takeLane(ctx, v.Lane)
	if err != nil {
		return VerifiablePoint{}, false, err
	}
	defer unlock()

	point, err := LoadPoint(ctx, v.DB, pointID)
	if err != nil {
		return point, false, err
	}
	if err := verifiable(point); err != nil {
		return point, false, err
	}

	// Сначала дешёвая проверка: если файла нет, читать нечего.
	alive, err := v.CheckIntegrity(ctx, point)
	if err != nil || !alive {
		return point, false, err
	}
	ok, err := v.ValidateRestorability(ctx, point)
	return point, ok, err
}

func verifiable(point VerifiablePoint) error {
	if point.State != "ALIVE" {
		return fmt.Errorf("%w: артефакт %s", ErrPointNotVerifiable, point.State)
	}
	if !point.MetaWritten {
		return fmt.Errorf("%w: meta.yml не дописан", ErrPointNotVerifiable)
	}
	return nil
}

func (v *Verifier) dueForDeepVerify(ctx context.Context, deepAfter time.Duration, limit int) ([]VerifiablePoint, error) {
	if limit <= 0 {
		limit = 10
	}
	threshold := v.now().Add(-deepAfter)

	rows, err := v.DB.QueryContext(ctx,
		`SELECT p.id, p.source_ref, s.engine, p.class_type, p.destination_ref,
		        p.artifact_key, p.artifact_size, p.artifact_hash, p.trust_status,
		        EXISTS(SELECT 1 FROM S_PointKeys k WHERE k.point_id = p.id)
		   FROM R_RecoveryPoints p
		   JOIN R_Sources s ON s.native_id = p.source_ref
		  WHERE p.artifact_state = 'ALIVE'
		    AND p.meta_yml_written = 1
		    AND (p.last_deep_verify_at IS NULL OR p.last_deep_verify_at < ?)
		  ORDER BY COALESCE(p.last_deep_verify_at, '0001-01-01'), p.created_at
		  LIMIT ?`, threshold, limit)
	if err != nil {
		return nil, fmt.Errorf("выбрать точки к проверке: %w", err)
	}
	defer rows.Close()

	var out []VerifiablePoint
	for rows.Next() {
		var p VerifiablePoint
		if err := rows.Scan(&p.ID, &p.SourceRef, &p.Engine, &p.MethodClass, &p.DestinationID,
			&p.Key, &p.Size, &p.Hash, &p.TrustStatus, &p.Encrypted); err != nil {
			return nil, fmt.Errorf("разобрать точку к проверке: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("выбрать точки к проверке: %w", err)
	}
	return out, nil
}

// LoadPoint читает точку для проверки или восстановления.
func LoadPoint(ctx context.Context, db *sql.DB, pointID string) (VerifiablePoint, error) {
	var p VerifiablePoint
	err := db.QueryRowContext(ctx,
		`SELECT p.id, p.source_ref, s.engine, p.class_type, p.destination_ref,
		        p.artifact_key, p.artifact_size, p.artifact_hash, p.trust_status,
		        EXISTS(SELECT 1 FROM S_PointKeys k WHERE k.point_id = p.id),
		        p.artifact_state, p.meta_yml_written
		   FROM R_RecoveryPoints p
		   JOIN R_Sources s ON s.native_id = p.source_ref
		  WHERE p.id = ?`, pointID).Scan(
		&p.ID, &p.SourceRef, &p.Engine, &p.MethodClass, &p.DestinationID,
		&p.Key, &p.Size, &p.Hash, &p.TrustStatus, &p.Encrypted,
		&p.State, &p.MetaWritten)
	if errors.Is(err, sql.ErrNoRows) {
		return p, fmt.Errorf("%w: %s", ErrPointNotFound, pointID)
	}
	if err != nil {
		return p, fmt.Errorf("прочитать точку %s: %w", pointID, err)
	}
	return p, nil
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now().UTC()
	}
	return time.Now().UTC()
}

// artifactDir — куда материализовать артефакт для стратегии, которой нужен
// файл. По умолчанию — staging ядра; стратегия, чей файл читает внешняя
// система (SQL Server), называет каталог сама (sdk.ArtifactPlacer, v1.3).
func artifactDir(
	ctx context.Context, method sdk.MethodStrategy, conn sdk.ConnectionInfo, fallback string, needFile bool,
) (string, error) {
	placer, ok := method.(sdk.ArtifactPlacer)
	if !needFile || !ok {
		return fallback, nil
	}
	dir, err := placer.ArtifactDir(ctx, conn)
	if err != nil {
		return "", fmt.Errorf("узнать, куда положить копию для стратегии: %w", err)
	}
	if dir == "" {
		return fallback, nil
	}
	// Каталог чужой (staging SQL Server): staging ядра чистится на старте,
	// а этот — здесь, по возрасту (v1.22).
	sweepStaleVerifyCopies(dir, time.Now())
	return dir, nil
}
