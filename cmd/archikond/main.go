// Команда archikond — демон инстанса Архикона.
//
// Поднимает состояние, разворачивает ключи по passphrase, периодически сканирует
// и распознаёт базы, крутит тик планировщика (снять что положено, вычистить что
// истекло, пожаловаться на то, чего нет), делает самобэкап по расписанию и
// держит локальный API с PWA. Чистый бинарь без passphrase встаёт в RECOVERY;
// инстанс с ключами, но без подходящей passphrase — в LOCKED и ждёт её в PWA.
//
// Скан выключен, пока не заданы каталоги/источники обнаружения (ARCHIKON_SCAN_*):
// молча обходить весь диск по умолчанию — не то, чего оператор ждёт.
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
	"sync"
	"syscall"
	"time"
	// База часовых поясов внутри бинарника. Без неё на сервере, где нет
	// установленного Go, time.LoadLocation("Asia/Yekaterinburg") отвечает
	// «unknown time zone»: у каждой политики есть часовой пояс, и планировщик
	// не запустил бы ни одной задачи. На машине разработки это не видно —
	// Go берёт базу из своего каталога установки.
	_ "time/tzdata"

	"github.com/archikon/archikon/internal/api"
	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/internal/store"
	"github.com/archikon/archikon/internal/webui"
	"github.com/archikon/archikon/pkg/sdk"
)

func main() {
	dataDir := flag.String("data", "var", "каталог состояния инстанса")
	interval := flag.Duration("tick", time.Minute, "период тика планировщика")
	rpo := flag.Duration("rpo", core.DefaultRPO, "через сколько без копии поднимать алерт")
	verifyAfter := flag.Duration("verify-after", 7*24*time.Hour, "как часто перепроверять точку целиком")
	verifyBatch := flag.Int("verify-batch", 5, "сколько точек проверять целиком за проход")
	listen := flag.String("listen", "127.0.0.1:8787", "адрес локального API")
	spaceEvery := flag.Duration("space-every", 30*time.Minute, "как часто замерять место в хранилищах, 0 — не замерять")
	lowSpacePct := flag.Int("low-space-pct", core.DefaultLowSpacePct, "свободно меньше этого процента — алерт о месте")
	flag.Parse()

	if err := run(*dataDir, *interval, *rpo, *verifyAfter, *verifyBatch, *listen, *spaceEvery, *lowSpacePct); err != nil {
		log.Fatalf("archikond: %v", err)
	}
}

func run(
	dataDir string, interval, rpo, verifyAfter time.Duration, verifyBatch int, listen string,
	spaceEvery time.Duration, lowSpacePct int,
) error {
	stagingDir := filepath.Join(dataDir, "staging")
	for _, dir := range []string{dataDir, stagingDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("создать каталог %s: %w", dir, err)
		}
	}

	dbPath := filepath.Join(dataDir, "archikon.db")
	restoredPath := dbPath + ".restored"
	// Подхват восстановленного при DR состояния — до открытия базы: горячую
	// подмену открытого файла делать нельзя (§6.2), поэтому файл вносится на
	// старте, пока БД ещё не открыта.
	if err := adoptRestored(dbPath, restoredPath); err != nil {
		return err
	}

	db, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	hasKeys, err := hasMasterKeys(db)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	passphrase := os.Getenv("ARCHIKON_PASSPHRASE")

	// Чистый инстанс без passphrase — это RECOVERY: восстанавливать с нуля.
	// Ключей нет, планировать нечего; поднимаем только API с DR-мастером и ждём.
	if !hasKeys && passphrase == "" {
		return serveRecovery(ctx, db, restoredPath, listen)
	}

	keyring, err := unlockOrInitialize(db, hasKeys, passphrase)
	if err != nil {
		return err
	}
	if keyring == nil {
		// Ключи есть, а фразы нет или она не подходит (её сменили в интерфейсе,
		// а переменную службы — нет): режим LOCKED, как обещает §12.2, а не
		// падение. Оператор разблокирует из PWA, дальше — обычный старт (v1.11).
		reason := "не задана"
		if passphrase != "" {
			reason = "не подходит"
		}
		log.Printf("archikon: ARCHIKON_PASSPHRASE %s — режим LOCKED, разблокируйте в интерфейсе на %s", reason, listen)
		if keyring, err = waitUnlock(ctx, db, listen); err != nil {
			return err
		}
		if keyring == nil {
			return nil // остановили, не разблокировав
		}
		log.Print("archikon: ключи развёрнуты из интерфейса")
	}

	registry := runtime.NewRegistry(db, keyring)
	connections := connectionResolver(db, keyring)
	methods := runtime.Methods{StateDir: dataDir}

	// Задача, прерванная падением демона, могла оставить постоянный снимок
	// тома: он держит место и лимит снимков. Убираем до первого тика, пока ни
	// одна задача не идёт (инв. 23).
	if removed, err := methods.SweepOrphans(); err != nil {
		log.Printf("archikon: убраны не все снимки-сироты: %v", err)
	} else if len(removed) > 0 {
		log.Printf("archikon: убраны снимки тома, оставшиеся от прерванных задач: %d", len(removed))
	}

	// Задачи, оборванные падением демона, держат семафор источника (инв. 22):
	// закрываем их до первого тика, пока ни одна задача не идёт (v1.9).
	if interrupted, err := core.SweepInterrupted(ctx, db); err != nil {
		return err
	} else if len(interrupted.Backups) > 0 || interrupted.Restores > 0 {
		log.Printf("archikon: закрыты задачи, оборванные остановкой: копий %d, восстановлений %d",
			len(interrupted.Backups), interrupted.Restores)
	}

	// Полоса задач (v1.9): копии и deep-проверки, по расписанию и по
	// требованию, идут по одной.
	lane := &sync.Mutex{}
	// Ход идущих копий и восстановлений (v1.12): пишут задачи, читает API.
	progress := core.NewProgress()
	verifier := &core.Verifier{
		DB:           db,
		Destinations: registry,
		Keys:         keyring,
		Methods:      methods.For,
		Connections:  connections,
		StagingDir:   stagingDir,
		Lane:         lane,
	}
	scheduler := &core.Scheduler{
		DB:           db,
		Keyring:      keyring,
		Destinations: registry,
		Methods:      methods.For,
		Connections:  connections,
		StagingDir:   stagingDir,
		RPO:          rpo,
		Lane:         lane,
		Progress:     progress,
	}
	jobs := core.NewOnDemand(ctx, scheduler, verifier)
	jobs.Logf = log.Printf
	// Задачи по требованию закрывают свои строки до закрытия базы; ждём их
	// после остановки API, чтобы новых запросов уже не было.
	defer jobs.Wait()

	// Самобэкап — своей горутиной (v1.11): главный цикл часами занят копиями.
	// Ждём его до закрытия базы; свой контекст — чтобы выход по ошибке старта
	// тоже его остановил.
	selfBackup := newSelfBackup(db, keyring, registry, stagingDir)
	selfCtx, selfStop := context.WithCancel(ctx)
	selfDone := make(chan struct{})
	go func() {
		defer close(selfDone)
		selfBackup.loop(selfCtx)
	}()
	// Замер места — своей горутиной на том же контексте (v1.13).
	spaceDone := make(chan struct{})
	go func() {
		defer close(spaceDone)
		spaceLoop(selfCtx, &core.SpaceMonitor{DB: db, Destinations: registry, LowPct: lowSpacePct}, spaceEvery)
	}()
	defer func() {
		selfStop()
		<-selfDone
		<-spaceDone
	}()

	scanner := newScanRunner(db)
	if scanner.enabled() {
		log.Printf("archikon: скан включён, период %s, поставщиков %d", scanner.every, len(scanner.providers))
	}

	server, err := startAPI(ctx, db, keyring, registry, methods, connections, jobs, selfBackup, progress, scanner, stagingDir, restoredPath, listen)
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
		scanner.maybeRun(ctx)
		tick(ctx, scheduler, verifier, verifyAfter, verifyBatch)
		select {
		case <-ctx.Done():
			log.Print("archikon: остановка")
			return nil
		case <-ticker.C:
		}
	}
}

// serveRecovery поднимает API чистого инстанса и ждёт DR или остановки.
// Планировщика и ключей нет — восстанавливать пока нечего.
func serveRecovery(ctx context.Context, db *sql.DB, restoredPath, listen string) error {
	log.Printf("archikon: режим RECOVERY, API на %s — ожидаю восстановление", listen)

	instance, err := api.NewInstance(ctx, db)
	if err != nil {
		return err
	}
	instance.RestoredPath = restoredPath

	server := &http.Server{
		Addr:              listen,
		Handler:           (&api.Server{DB: db, Instance: instance, WebUI: webui.Handler(), Log: log.Default()}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("занять адрес %s: %w", listen, err)
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("archikon: API остановлен: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	return nil
}

// adoptRestored вносит восстановленное DR-мастером состояние на место рабочей
// базы.
//
// Затирать НАСТОЯЩУЮ базу восстановленной молча нельзя — это потеря данных.
// Но пустую базу затирать можно и нужно: RECOVERY-демон, принимавший restore,
// оставил после себя пустой archikon.db (миграции его создают), и без замены
// перезапуск так и вставал бы в RECOVERY. «Пустая» = без мастер-ключей: у
// настоящего состояния они есть всегда.
func adoptRestored(dbPath, restoredPath string) error {
	if _, err := os.Stat(restoredPath); err != nil {
		return nil // нечего подхватывать
	}

	if _, err := os.Stat(dbPath); err == nil {
		populated, err := workingDBPopulated(dbPath)
		if err != nil {
			return err
		}
		if populated {
			return fmt.Errorf(
				"есть и настоящая рабочая база, и восстановленная (%s): уберите одну вручную, молча затирать нельзя",
				restoredPath)
		}
		// Пустой плейсхолдер от RECOVERY — сносим вместе со спутниками WAL.
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(dbPath + suffix)
		}
	}

	if err := os.Rename(restoredPath, dbPath); err != nil {
		return fmt.Errorf("внести восстановленное состояние: %w", err)
	}
	log.Print("archikon: восстановленное состояние внесено, продолжаю штатный старт")
	return nil
}

// workingDBPopulated — есть ли в базе настоящее состояние (мастер-ключи).
func workingDBPopulated(dbPath string) (bool, error) {
	db, err := store.Open(dbPath)
	if err != nil {
		return false, fmt.Errorf("проверить рабочую базу: %w", err)
	}
	defer func() { _ = db.Close() }()
	return hasMasterKeys(db)
}

func hasMasterKeys(db *sql.DB) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM S_MasterKeys`).Scan(&n); err != nil {
		return false, fmt.Errorf("проверить ключи: %w", err)
	}
	return n > 0, nil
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
// (инв. 30). Токены — из окружения (первый вход, аварийный ключ) и выпущенные в
// интерфейсе (v1.11). Сами токен не придумываем: записать его в лог хуже, чем
// попросить оператора задать переменную.
func startAPI(
	ctx context.Context, db *sql.DB, keyring *crypto.Keyring, registry *runtime.Registry, methods runtime.Methods,
	connections core.ConnectionResolver, jobs api.Jobs, selfBackup api.SelfBackup,
	progress *core.Progress, scanner api.Scanner,
	stagingDir, restoredPath, listen string,
) (*http.Server, error) {
	instance, err := api.NewInstance(ctx, db)
	if err != nil {
		return nil, err
	}
	instance.RestoredPath = restoredPath
	// Ключи уже развёрнуты при старте — второй раз passphrase не спрашиваем.
	instance.Adopt(keyring)

	tokens := envTokens()
	if len(tokens) == 0 {
		log.Print("archikon: токенов в окружении нет — пускают только выпущенные в интерфейсе")
	}

	return serve(listen, &api.Server{
		DB:          db,
		Instance:    instance,
		Registry:    registry,
		Methods:     methods.For,
		Connections: connections,
		Jobs:        jobs,
		SelfBackup:  selfBackup,
		Progress:    progress,
		Scanner:     scanner,
		StagingDir:  stagingDir,
		Tokens:      tokens,
		WebUI:       webui.Handler(),
		Log:         log.Default(),
	})
}

// serve занимает адрес и отдаёт API в фоне.
func serve(listen string, apiServer *api.Server) (*http.Server, error) {
	server := &http.Server{
		Addr:              listen,
		Handler:           apiServer.Handler(),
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

// envTokens — токены из окружения службы: первый вход и аварийный ключ.
// Остальные выпускаются в интерфейсе и живут в S_ApiTokens (v1.11).
func envTokens() map[string]string {
	tokens := map[string]string{}
	if token := os.Getenv("ARCHIKON_TOKEN_OPERATOR"); token != "" {
		tokens[token] = api.RoleOperator
	}
	if token := os.Getenv("ARCHIKON_TOKEN_VIEWER"); token != "" {
		tokens[token] = api.RoleViewer
	}
	return tokens
}

// waitUnlock держит API в режиме LOCKED, пока оператор не введёт passphrase в
// PWA (§12.2, v1.11). Отдаёт развёрнутые ключи или nil, если демон
// остановили раньше. Планировщик в это время не работает: без ключей ему
// нечем шифровать копии.
func waitUnlock(ctx context.Context, db *sql.DB, listen string) (*crypto.Keyring, error) {
	instance, err := api.NewInstance(ctx, db)
	if err != nil {
		return nil, err
	}
	server, err := serve(listen, &api.Server{
		DB: db, Instance: instance, Tokens: envTokens(), WebUI: webui.Handler(), Log: log.Default(),
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		// Ответ на разблокировку должен уйти до остановки: Shutdown его дождётся.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	select {
	case <-ctx.Done():
		return nil, nil
	case <-instance.Unlocked():
	}
	return instance.Keyring()
}

// unlockOrInitialize: чистый инстанс создаёт мастер-ключ, поднятый — разворачивает.
// Различать эти случаи важно: LOCKED — «расшифруй меня», RECOVERY — «восстанови
// с нуля» (§12.2), и второй сценарий выполняется мастером DR, а не молча здесь.
//
// Ключи есть, а фразы нет или она не подходит — nil без ошибки: это LOCKED,
// его решает вызывающий (v1.11).
func unlockOrInitialize(db *sql.DB, hasKeys bool, passphrase string) (*crypto.Keyring, error) {
	if !hasKeys {
		log.Print("archikon: мастер-ключ не найден, инициализирую инстанс")
		return crypto.Initialize(context.Background(), db, passphrase, crypto.DefaultKDF)
	}
	if passphrase == "" {
		return nil, nil
	}
	keyring, err := crypto.Unlock(context.Background(), db, passphrase)
	if errors.Is(err, crypto.ErrWrongPassphrase) {
		return nil, nil
	}
	return keyring, err
}

// connectionResolver собирает подключение источника: observed-адрес из
// R_Sources, настройки метода оператора (method_settings) поверх — и креды из
// S_Secrets под мастер-ключом.
func connectionResolver(db *sql.DB, keyring *crypto.Keyring) core.ConnectionResolver {
	return func(ctx context.Context, src core.ProtectedSource) (sdk.ConnectionInfo, error) {
		var conn1C, connDB, settings sql.NullString
		if err := db.QueryRowContext(ctx,
			`SELECT connection_1c, connection_db, method_settings FROM R_Sources WHERE native_id = ?`,
			src.NativeID).Scan(&conn1C, &connDB, &settings); err != nil {
			return sdk.ConnectionInfo{}, fmt.Errorf("прочитать подключение источника %s: %w", src.NativeID, err)
		}
		merged, err := runtime.MergeConnDB(connDB.String, settings.String)
		if err != nil {
			return sdk.ConnectionInfo{}, fmt.Errorf("источник %s: %w", src.NativeID, err)
		}

		creds, err := keyring.Secret(ctx, crypto.ScopeDBBackup, src.NativeID)
		if err != nil && !errors.Is(err, crypto.ErrSecretNotFound) {
			return sdk.ConnectionInfo{}, err
		}

		return sdk.ConnectionInfo{
			Conn1C: conn1C.String,
			ConnDB: merged,
			Creds:  creds,
		}, nil
	}
}
