// Команда archikond — демон инстанса Архикона.
//
// Поднимает состояние, разворачивает ключи по passphrase, крутит тик
// планировщика (снять что положено, вычистить что истекло, пожаловаться на то,
// чего нет) и держит локальный API.
//
// Чего здесь пока нет: сканеров и DR-мастера. Источники заводятся снаружи —
// сам себя инстанс их искать ещё не умеет.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/archikon/archikon/internal/api"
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
	verifyAfter := flag.Duration("verify-after", 7*24*time.Hour, "как часто перепроверять точку целиком")
	verifyBatch := flag.Int("verify-batch", 5, "сколько точек проверять целиком за проход")
	listen := flag.String("listen", "127.0.0.1:8787", "адрес локального API")
	flag.Parse()

	if err := run(*dataDir, *interval, *rpo, *verifyAfter, *verifyBatch, *listen); err != nil {
		log.Fatalf("archikond: %v", err)
	}
}

func run(dataDir string, interval, rpo, verifyAfter time.Duration, verifyBatch int, listen string) error {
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
	connections := connectionResolver(db, keyring)
	verifier := &core.Verifier{
		DB:           db,
		Destinations: registry,
		Keys:         keyring,
		Methods:      runtime.MethodFor,
		Connections:  connections,
		StagingDir:   stagingDir,
	}
	scheduler := &core.Scheduler{
		DB:           db,
		Keyring:      keyring,
		Destinations: registry,
		Methods:      runtime.MethodFor,
		Connections:  connections,
		StagingDir:   stagingDir,
		RPO:          rpo,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	server, err := startAPI(ctx, db, keyring, registry, connections, stagingDir, listen)
	if err != nil {
		return err
	}
	defer func() {
		// Останавливаем без отменённого контекста: иначе завершение выглядит
		// как обрыв соединений вместо штатного закрытия.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	log.Printf("archikon: режим NORMAL, тик %s, API на %s", interval, listen)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		tick(ctx, scheduler, verifier, verifyAfter, verifyBatch)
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
func tick(
	ctx context.Context, scheduler *core.Scheduler, verifier *core.Verifier,
	verifyAfter time.Duration, verifyBatch int,
) {
	defer verifyPass(ctx, verifier, verifyAfter, verifyBatch)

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

// verifyPass гоняет deep-проверку выборочно — это главный operational cost
// системы (§10.7), и запускать её на всё подряд каждый тик нельзя.
func verifyPass(ctx context.Context, verifier *core.Verifier, after time.Duration, batch int) {
	report, err := verifier.Pass(ctx, after, batch)
	if err != nil {
		log.Printf("archikon: проход проверки прерван: %v", err)
		return
	}
	if len(report.Confirmed) > 0 {
		log.Printf("archikon: подтверждено точек: %d", len(report.Confirmed))
	}
	// Регрессия — самое важное, что может сказать проверка: копия, на которую
	// рассчитывали, перестала быть рабочей.
	for _, point := range report.Regressed {
		log.Printf("archikon: ТОЧКА %s ПЕРЕСТАЛА БЫТЬ ВОССТАНОВИМОЙ", point)
	}
	for point, err := range report.Failures {
		log.Printf("archikon: проверка точки %s: %v", point, err)
	}
}

// startAPI поднимает локальный API.
//
// Слушаем петлю: интерфейс локальный, обзор парка — снаружи через метрики
// (инв. 30). Токены задаются переменными окружения; без операторского токена
// API поднимается только на чтение — так безопаснее, чем придумать токен самим
// и записать его в лог.
func startAPI(
	ctx context.Context, db *sql.DB, keyring *crypto.Keyring, registry *runtime.Registry,
	connections core.ConnectionResolver, stagingDir, listen string,
) (*http.Server, error) {
	instance, err := api.NewInstance(ctx, db)
	if err != nil {
		return nil, err
	}
	// Ключи уже развёрнуты при старте — второй раз passphrase не спрашиваем.
	instance.Adopt(keyring)

	tokens := map[string]string{}
	if token := os.Getenv("ARCHIKON_TOKEN_OPERATOR"); token != "" {
		tokens[token] = api.RoleOperator
	}
	if token := os.Getenv("ARCHIKON_TOKEN_VIEWER"); token != "" {
		tokens[token] = api.RoleViewer
	}
	if len(tokens) == 0 {
		log.Print("archikon: токены не заданы, API отвечает 401 на всё, кроме /state")
	}

	server := &http.Server{
		Addr: listen,
		Handler: (&api.Server{
			DB:          db,
			Instance:    instance,
			Registry:    registry,
			Methods:     runtime.MethodFor,
			Connections: connections,
			StagingDir:  stagingDir,
			Tokens:      tokens,
			Log:         log.Default(),
		}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("занять адрес %s: %w", listen, err)
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("archikon: API остановлен: %v", err)
		}
	}()
	return server, nil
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
