// Команда archikond — демон инстанса Архикона.
//
// Поднимает состояние, разворачивает ключи по passphrase и крутит тик
// планировщика: снять что положено, вычистить что истекло, пожаловаться на то,
// чего нет.
//
// Чего здесь пока нет: локального API, сканеров и DR-мастера. Соответственно
// источники и политики заводятся снаружи, через журнал намерений.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/internal/store"
	"github.com/archikon/archikon/pkg/sdk"
)

func main() {
	dataDir := flag.String("data", "var", "каталог состояния инстанса")
	interval := flag.Duration("tick", time.Minute, "период тика планировщика")
	rpo := flag.Duration("rpo", core.DefaultRPO, "через сколько без копии поднимать алерт")
	flag.Parse()

	if err := run(*dataDir, *interval, *rpo); err != nil {
		log.Fatalf("archikond: %v", err)
	}
}

func run(dataDir string, interval, rpo time.Duration) error {
	stagingDir := filepath.Join(dataDir, "staging")
	for _, dir := range []string{dataDir, stagingDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("создать каталог %s: %w", dir, err)
		}
	}

	db, err := store.Open(filepath.Join(dataDir, "archikon.db"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	// Passphrase — через переменную окружения: в аргументах командной строки
	// она видна всей машине через список процессов.
	passphrase := os.Getenv("ARCHIKON_PASSPHRASE")
	if passphrase == "" {
		return errors.New("не задана ARCHIKON_PASSPHRASE: без неё ключи не развернуть (режим LOCKED)")
	}

	keyring, err := unlockOrInitialize(db, passphrase)
	if err != nil {
		return err
	}

	registry := runtime.NewRegistry(db, keyring)
	scheduler := &core.Scheduler{
		DB:           db,
		Keyring:      keyring,
		Destinations: registry,
		Methods:      runtime.MethodFor,
		Connections:  connectionResolver(db, keyring),
		StagingDir:   stagingDir,
		RPO:          rpo,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("archikon: режим NORMAL, тик %s", interval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		tick(ctx, scheduler)
		select {
		case <-ctx.Done():
			log.Print("archikon: остановка")
			return nil
		case <-ticker.C:
		}
	}
}

// tick не роняет демон на ошибке прохода: упавшая задача — повод для алерта,
// а не для остановки защиты остальных баз.
func tick(ctx context.Context, scheduler *core.Scheduler) {
	report, err := scheduler.Tick(ctx)
	if err != nil {
		log.Printf("archikon: тик прерван: %v", err)
		return
	}
	if len(report.Started) > 0 {
		log.Printf("archikon: сняты копии: %v", report.Started)
	}
	for source, err := range report.Failed {
		log.Printf("archikon: источник %s: %v", source, err)
	}
	if len(report.Rotation.Deleted) > 0 {
		log.Printf("archikon: ротация вычистила точек: %d", len(report.Rotation.Deleted))
	}
	for point, err := range report.Rotation.Failures {
		log.Printf("archikon: точка %s: %v", point, err)
	}
}

// unlockOrInitialize: чистый инстанс создаёт мастер-ключ, поднятый — разворачивает.
// Различать эти случаи важно: LOCKED — «расшифруй меня», RECOVERY — «восстанови
// с нуля» (§12.2), и второй сценарий выполняется мастером DR, а не молча здесь.
func unlockOrInitialize(db *sql.DB, passphrase string) (*crypto.Keyring, error) {
	keyring, err := crypto.Unlock(context.Background(), db, passphrase)
	if err == nil {
		return keyring, nil
	}
	if !errors.Is(err, crypto.ErrNoMasterKey) {
		return nil, err
	}

	log.Print("archikon: мастер-ключ не найден, инициализирую инстанс")
	return crypto.Initialize(context.Background(), db, passphrase, crypto.DefaultKDF)
}

// connectionResolver собирает подключение источника: адрес из R_Sources,
// креды — из S_Secrets под мастер-ключом.
func connectionResolver(db *sql.DB, keyring *crypto.Keyring) core.ConnectionResolver {
	return func(ctx context.Context, src core.ProtectedSource) (sdk.ConnectionInfo, error) {
		var conn1C, connDB sql.NullString
		if err := db.QueryRowContext(ctx,
			`SELECT connection_1c, connection_db FROM R_Sources WHERE native_id = ?`,
			src.NativeID).Scan(&conn1C, &connDB); err != nil {
			return sdk.ConnectionInfo{}, fmt.Errorf("прочитать подключение источника %s: %w", src.NativeID, err)
		}

		creds, err := keyring.Secret(ctx, crypto.ScopeDBBackup, src.NativeID)
		if err != nil && !errors.Is(err, crypto.ErrSecretNotFound) {
			return sdk.ConnectionInfo{}, err
		}

		return sdk.ConnectionInfo{
			Conn1C: conn1C.String,
			ConnDB: connDB.String,
			Creds:  creds,
		}, nil
	}
}
