package main

import (
	"context"
	"database/sql"
	"log"
	"os"
	"time"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/internal/selfbackup"
	"github.com/archikon/archikon/internal/store"
)

// selfBackupRunner складывает состояние инстанса в назначение по расписанию
// (§12.3). По расписанию, а не при каждой задаче: дамп целен, но не бесплатен.
//
// Настраивается переменными окружения:
//
//	ARCHIKON_SELFBACKUP_DEST  — id назначения (обычный R_Destinations)
//	ARCHIKON_SELFBACKUP_EVERY — период (например 6h), по умолчанию сутки
type selfBackupRunner struct {
	db         *sql.DB
	keyring    *crypto.Keyring
	registry   *runtime.Registry
	stagingDir string
	destID     string
	every      time.Duration
	last       time.Time
	// now подменяется в тестах; в бою — time.Now.
	now func() time.Time
}

func newSelfBackup(
	db *sql.DB, keyring *crypto.Keyring, registry *runtime.Registry, stagingDir string,
) *selfBackupRunner {
	runner := &selfBackupRunner{
		db:         db,
		keyring:    keyring,
		registry:   registry,
		stagingDir: stagingDir,
		destID:     os.Getenv("ARCHIKON_SELFBACKUP_DEST"),
		every:      24 * time.Hour,
		now:        time.Now,
	}
	if raw := os.Getenv("ARCHIKON_SELFBACKUP_EVERY"); raw != "" {
		if every, err := time.ParseDuration(raw); err == nil {
			runner.every = every
		} else {
			log.Printf("archikon: не разобрал ARCHIKON_SELFBACKUP_EVERY=%q, беру сутки", raw)
		}
	}
	return runner
}

func (r *selfBackupRunner) maybeRun(ctx context.Context) {
	if r.destID == "" {
		// Самобэкап не настроен. Это отдельный операционный риск (сапожник без
		// сапог), но навязывать назначение силой нельзя: оператор мог не завести
		// его ещё. Молчим здесь, а «самобэкап не отработал» — дело алерта по
		// расписанию, когда назначение задано.
		return
	}
	if !r.last.IsZero() && r.now().Sub(r.last) < r.every {
		return
	}

	storage, creds, err := r.registry.For(ctx, r.destID)
	if err != nil {
		log.Printf("archikon: самобэкап — назначение %s недоступно: %v", r.destID, err)
		return
	}

	key, err := selfbackup.Create(ctx, selfbackup.Deps{
		Snapshotter: store.NewSnapshot(r.db),
		Keyring:     r.keyring,
		Storage:     storage,
		Creds:       creds,
		StagingDir:  r.stagingDir,
	}, r.now())
	if err != nil {
		// Самобэкап не отработал — чинить первым (§11.1): без него DR невозможен.
		log.Printf("archikon: САМОБЭКАП НЕ ОТРАБОТАЛ: %v", err)
		return
	}
	r.last = r.now()
	log.Printf("archikon: самобэкап сохранён: %s", key)
}
