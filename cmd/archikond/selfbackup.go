package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/archikon/archikon/internal/api"
	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/selfbackup"
	"github.com/archikon/archikon/internal/store"
	"github.com/archikon/archikon/pkg/sdk"
)

// destinationResolver — откуда раннер берёт плагин назначения с кредами
// (runtime.Registry; в тестах — папка).
type destinationResolver interface {
	For(ctx context.Context, destinationID string) (sdk.StoragePlugin, []byte, error)
}

// selfBackupRunner складывает состояние инстанса в назначение по расписанию
// (§12.3). По расписанию, а не при каждой задаче: дамп целен, но не бесплатен.
//
// Настройка — намерение InstanceSetting «selfbackup» (v1.11): назначение и
// период, меняются без перезапуска. Пока его нет — переменные окружения:
//
//	ARCHIKON_SELFBACKUP_DEST  — id назначения (обычный R_Destinations)
//	ARCHIKON_SELFBACKUP_EVERY — период (например 6h), по умолчанию сутки
//
// Живёт своей горутиной, а не в главном цикле: тот занят копиями часами, а
// самобэкап не должен ждать ночного прохода.
type selfBackupRunner struct {
	db         *sql.DB
	keyring    selfbackup.KEKSealer
	registry   destinationResolver
	stagingDir string
	envDest    string
	envEvery   time.Duration
	// now подменяется в тестах; в бою — time.Now.
	now  func() time.Time
	wake chan struct{}

	mu        sync.Mutex
	last      time.Time // последний удачный: снятый этим процессом или найденный в назначении
	lastKey   string
	lastDest  string // назначение, к которому относится last
	lastErr   string
	lastErrAt time.Time
	running   bool
	forced    bool
}

const (
	defaultSelfBackupEvery = 24 * time.Hour
	// selfBackupRetry — через сколько повторять после неудачи.
	selfBackupRetry = 15 * time.Minute
)

func newSelfBackup(
	db *sql.DB, keyring selfbackup.KEKSealer, registry destinationResolver, stagingDir string,
) *selfBackupRunner {
	runner := &selfBackupRunner{
		db:         db,
		keyring:    keyring,
		registry:   registry,
		stagingDir: stagingDir,
		envDest:    os.Getenv("ARCHIKON_SELFBACKUP_DEST"),
		envEvery:   defaultSelfBackupEvery,
		now:        time.Now,
		wake:       make(chan struct{}, 1),
	}
	if raw := os.Getenv("ARCHIKON_SELFBACKUP_EVERY"); raw != "" {
		if every, err := time.ParseDuration(raw); err == nil {
			runner.envEvery = every
		} else {
			log.Printf("archikon: не разобрал ARCHIKON_SELFBACKUP_EVERY=%q, беру сутки", raw)
		}
	}
	return runner
}

// selfBackupConfig — действующая настройка и откуда она.
type selfBackupConfig struct {
	dest   string
	every  time.Duration
	source string // setting | env | none
}

func (r *selfBackupRunner) config(ctx context.Context) (selfBackupConfig, error) {
	var raw string
	err := r.db.QueryRowContext(ctx,
		`SELECT value FROM R_InstanceSettings WHERE key = ?`, intent.SettingSelfBackup).Scan(&raw)
	switch {
	case err == nil:
		var setting intent.SelfBackupSetting
		if err := json.Unmarshal([]byte(raw), &setting); err != nil {
			return selfBackupConfig{}, fmt.Errorf("разобрать настройку самобэкапа: %w", err)
		}
		every, err := time.ParseDuration(setting.Every)
		if err != nil || every <= 0 {
			every = defaultSelfBackupEvery
		}
		// Пустое назначение в настройке — оператор выключил самобэкап
		// осознанно; окружение его не включает обратно.
		return selfBackupConfig{dest: setting.DestinationID, every: every, source: "setting"}, nil
	case errors.Is(err, sql.ErrNoRows):
		if r.envDest != "" {
			return selfBackupConfig{dest: r.envDest, every: r.envEvery, source: "env"}, nil
		}
		return selfBackupConfig{source: "none"}, nil
	default:
		return selfBackupConfig{}, fmt.Errorf("прочитать настройку самобэкапа: %w", err)
	}
}

// loop — проверка раз в минуту и по просьбе «сделать сейчас».
func (r *selfBackupRunner) loop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		r.maybeRun(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.wake:
		}
	}
}

func (r *selfBackupRunner) maybeRun(ctx context.Context) {
	cfg, err := r.config(ctx)
	if err != nil {
		log.Printf("archikon: самобэкап — %v", err)
		return
	}
	if cfg.dest == "" {
		// Самобэкап не настроен. Навязывать назначение силой нельзя, но и
		// молчать нельзя: после потери сервера восстанавливать будет не из
		// чего — алерт раз в сутки (мастер §11.6, v1.18).
		if err := core.RaiseOnce(ctx, r.db, core.Alert{
			Class:    sdk.ClassOperational,
			Type:     core.AlertSelfBackupNotConfigured,
			Severity: sdk.SeverityHigh,
			Payload:  map[string]any{"что_сделать": "выбрать хранилище в «Настройки → Самобэкап»"},
		}, core.ReadinessDaily); err != nil {
			log.Printf("archikon: алерт о самобэкапе не записан: %v", err)
		}
		return
	}

	r.mu.Lock()
	forced := r.forced
	r.forced = false
	known := r.lastDest == cfg.dest
	last := r.last
	failedAt := r.lastErrAt
	r.mu.Unlock()

	if !forced {
		// После неудачи — пауза: недоступное назначение иначе означало бы
		// снимок и попытку заливки каждую минуту. Алерт уже поднят.
		if !failedAt.IsZero() && r.now().Sub(failedAt) < selfBackupRetry {
			return
		}
		if !known {
			// Первый взгляд на это назначение (старт процесса или новая
			// настройка): последний самобэкап — в нём самом. Иначе каждый
			// перезапуск демона снимал бы лишний.
			last = r.probe(ctx, cfg.dest)
		}
		if !last.IsZero() && r.now().Sub(last) < cfg.every {
			return
		}
	}
	r.run(ctx, cfg)
}

// probe находит последний самобэкап в назначении и запоминает его.
func (r *selfBackupRunner) probe(ctx context.Context, dest string) time.Time {
	var newest time.Time
	if storage, creds, err := r.registry.For(ctx, dest); err == nil {
		if stored, err := selfbackup.ListNewest(ctx, storage, creds, 1); err == nil && len(stored) > 0 {
			newest = stored[0].CreatedAt
		}
	}
	r.mu.Lock()
	r.last, r.lastDest = newest, dest
	if newest.IsZero() {
		r.lastKey = ""
	}
	r.mu.Unlock()
	return newest
}

func (r *selfBackupRunner) run(ctx context.Context, cfg selfBackupConfig) {
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()

	key, err := r.create(ctx, cfg.dest)

	r.mu.Lock()
	r.running = false
	if err != nil {
		r.lastErr, r.lastErrAt = err.Error(), r.now()
	} else {
		r.last, r.lastKey, r.lastDest, r.lastErr = r.now(), key, cfg.dest, ""
	}
	r.mu.Unlock()

	if err != nil {
		if ctx.Err() != nil {
			return // демон останавливается — это не сбой самобэкапа
		}
		// Самобэкап не отработал — чинить первым (§11.1): без него DR невозможен.
		log.Printf("archikon: САМОБЭКАП НЕ ОТРАБОТАЛ: %v", err)
		if err := core.RaiseOnce(ctx, r.db, core.Alert{
			Class:    sdk.ClassOperational,
			Type:     core.AlertSelfBackupFailed,
			Severity: sdk.SeverityHigh,
			Payload:  map[string]any{"reason": err.Error(), "назначение": cfg.dest},
		}, 6*time.Hour); err != nil {
			log.Printf("archikon: алерт о самобэкапе не записан: %v", err)
		}
		return
	}
	log.Printf("archikon: самобэкап сохранён: %s", key)
}

func (r *selfBackupRunner) create(ctx context.Context, dest string) (string, error) {
	storage, creds, err := r.registry.For(ctx, dest)
	if err != nil {
		return "", fmt.Errorf("назначение %s недоступно: %w", dest, err)
	}
	return selfbackup.Create(ctx, selfbackup.Deps{
		Snapshotter: store.NewSnapshot(r.db),
		Keyring:     r.keyring,
		Storage:     storage,
		Creds:       creds,
		StagingDir:  r.stagingDir,
	}, r.now())
}

// RunNow — «сделать сейчас» (v1.11): снимается при ближайшем проходе цикла,
// не дожидаясь периода.
func (r *selfBackupRunner) RunNow() error {
	cfg, err := r.config(context.Background())
	if err != nil {
		return err
	}
	if cfg.dest == "" {
		return api.ErrSelfBackupOff
	}
	r.mu.Lock()
	r.forced = true
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default: // просьба уже ждёт
	}
	return nil
}

// Status — настройка, что было и что лежит в назначении.
func (r *selfBackupRunner) Status(ctx context.Context) (api.SelfBackupStatus, error) {
	cfg, err := r.config(ctx)
	if err != nil {
		return api.SelfBackupStatus{}, err
	}
	st := api.SelfBackupStatus{Source: cfg.source, DestinationID: cfg.dest, Stored: []api.StoredSelfBackup{}}
	if cfg.dest != "" {
		st.Every = fmtEvery(cfg.every)
	}

	r.mu.Lock()
	if r.lastDest == cfg.dest && !r.last.IsZero() {
		at := r.last.UTC()
		st.LastAt, st.LastKey = &at, r.lastKey
	}
	if r.lastErr != "" {
		at := r.lastErrAt.UTC()
		st.LastError, st.LastErrorAt = r.lastErr, &at
	}
	st.Running = r.running
	r.mu.Unlock()

	if cfg.dest == "" {
		return st, nil
	}
	storage, creds, err := r.registry.For(ctx, cfg.dest)
	if err != nil {
		st.StoredError = err.Error()
	} else if stored, err := selfbackup.ListNewest(ctx, storage, creds, 5); err != nil {
		st.StoredError = err.Error()
	} else {
		for _, s := range stored {
			st.Stored = append(st.Stored, api.StoredSelfBackup{Key: s.Key, CreatedAt: s.CreatedAt.UTC(), SizeBytes: s.SizeBytes})
		}
	}
	// Процесс мог ещё не заглянуть в назначение — последний виден по нему.
	if st.LastAt == nil && len(st.Stored) > 0 {
		at := st.Stored[0].CreatedAt
		st.LastAt, st.LastKey = &at, st.Stored[0].Key
	}
	next := r.now().UTC()
	if st.LastAt != nil {
		if due := st.LastAt.Add(cfg.every); due.After(next) {
			next = due
		}
	}
	st.NextAt = &next
	return st, nil
}

// fmtEvery — 6h вместо 6h0m0s: так период и вводят.
func fmtEvery(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}
