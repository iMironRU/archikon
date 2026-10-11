// Package mssql — реализация метода `mssql_native`: полная копия средствами
// самого SQL Server (`BACKUP DATABASE`).
//
// Основание: archikon.md §8.1, design-doc §4.1.
//
// Класс — Physical, консистентность — application: СУБД снимает копию живой
// базы сама, пользователей выгонять не нужно (инв. 17).
//
// Главная особенность, определяющая всю реализацию: `BACKUP DATABASE TO DISK`
// пишет файл на машине SQL Server, а не там, где работает Архикон. В двухзвенке
// это разные хосты (мастер §14). Поэтому стратегии нужны два взгляда на одно
// место: путь, каким его видит SQL Server, и путь, каким его видит Архикон.
// Когда SQL Server на той же машине, это один каталог — каталог бэкапов
// экземпляра (staging.go).
package mssql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	_ "github.com/microsoft/go-mssqldb"

	"github.com/archikon/archikon/pkg/sdk"
)

// Staging — одно и то же место, видимое с двух сторон.
//
// Локально: SQL Server пишет в `D:\backup`, Архикон читает `\\SRV-SQL\backup`.
// Если пути совпадают (Архикон стоит на том же хосте), достаточно заполнить оба
// одинаково — или не заполнять вовсе: тогда берётся каталог бэкапов экземпляра.
type Staging struct {
	SQLServerPath string `json:"sql_server_path"` // куда пишет BACKUP DATABASE
	LocalPath     string `json:"local_path"`      // где этот же файл читает Архикон
}

// Config — то, что ядро кладёт в ConnectionInfo.ConnDB: адрес сервера и имя
// базы (observed, от 1С, инв. 10) вместе с настройками метода, которые задал
// оператор (staging, сжатие, перемещения). Секретов здесь нет: логин и пароль
// приходят отдельно, в Creds.
type Config struct {
	Server      string  `json:"server"` // как пишет 1С: host\instance,port
	Port        int     `json:"port"`
	Database    string  `json:"database"`
	Staging     Staging `json:"staging"`
	Compression bool    `json:"compression"`
	// Relocations — куда положить файлы базы при восстановлении. Не заданы —
	// раскладку строит planRelocations.
	Relocations []FileRelocation `json:"relocations,omitempty"`
	// TODO(открытый вопрос, мастер §15): таблица алиасов СУБД. 1С отдаёт
	// `.\SQLEXPRESS` и NetBIOS-имена, не резолвящиеся из сегмента Архикона;
	// пока адрес берётся как есть.
}

// Credentials — отдельная учётка с правом бэкапа (мастер §14):
// 1С-овскую вслепую не переиспользуем.
type Credentials struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// Strategy — реализация контракта метода.
type Strategy struct{}

var (
	_ sdk.MethodStrategy = (*Strategy)(nil)
	_ sdk.ArtifactPlacer = (*Strategy)(nil)
)

func New() *Strategy { return &Strategy{} }

func (s *Strategy) Manifest() sdk.MethodManifest {
	return sdk.MethodManifest{
		ClassType:        sdk.ClassPhysical,
		ConsistencyLevel: sdk.ConsistencyApplication,
		// BACKUP DATABASE пишет файл на стороне SQL Server; из этого файла
		// стратегия отдаёт копию ядру потоком — второй копии в staging ядра не
		// нужно (мастер §8.1: поток ✔).
		SupportsStreaming:     true,
		Platform:              sdk.PlatformAny,
		ProvidesLineage:       true, // family_guid
		ProvidesRestoreSignal: true, // msdb.dbo.restorehistory
		VerifyRequiresFile:    true, // RESTORE VERIFYONLY читает файл, не поток
		RestoreRequiresFile:   true,
		// Managed-СУБД отложены (мастер §2): у них нет файловой системы,
		// куда SQL Server мог бы писать копию.
		ManagedCompatible: false,
	}
}

func (s *Strategy) Probe(ctx context.Context, conn sdk.ConnectionInfo) (sdk.ProbeResult, error) {
	cfg, err := parseConfig(conn)
	if err != nil {
		return sdk.ProbeResult{}, err
	}
	if len(conn.Creds) == 0 {
		// Без учётки задача упадёт на входе; сказать об этом заранее и
		// по-человечески дешевле, чем ждать «login failed».
		return sdk.ProbeResult{
			Status:  sdk.ProbeDegraded,
			Reasons: []string{"не задана учётка бэкапа СУБД: отдельный логин с правом BACKUP DATABASE (мастер §14)"},
		}, nil
	}
	db, err := open(ctx, cfg, conn.Creds)
	if err != nil {
		// Соединение не встало — 1С видна, СУБД нет: это Degraded, а не отказ
		// навсегда. Причину отдаём наружу, она попадёт в алерт.
		return sdk.ProbeResult{
			Status:  sdk.ProbeDegraded,
			Reasons: []string{fmt.Sprintf("нет соединения с СУБД: %v", err)},
		}, nil
	}
	defer func() { _ = db.Close() }()

	var state string
	err = db.QueryRowContext(ctx,
		`SELECT state_desc FROM sys.databases WHERE name = @p1`, cfg.Database).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return sdk.ProbeResult{
			Status:  sdk.ProbeImpossible,
			Reasons: []string{fmt.Sprintf("база %q на сервере не найдена", cfg.Database)},
		}, nil
	}
	if err != nil {
		return sdk.ProbeResult{
			Status:  sdk.ProbeDegraded,
			Reasons: []string{fmt.Sprintf("не удалось прочитать состояние базы: %v", err)},
		}, nil
	}

	var reasons []string
	if state != "ONLINE" {
		reasons = append(reasons, fmt.Sprintf("база в состоянии %s", state))
	}

	// Право проверяем заранее: узнать об его отсутствии на середине копии
	// терабайтной базы — худший из возможных вариантов.
	var allowed sql.NullInt64
	if err := db.QueryRowContext(ctx,
		`SELECT HAS_PERMS_BY_NAME(@p1, 'DATABASE', 'BACKUP DATABASE')`, cfg.Database,
	).Scan(&allowed); err != nil {
		reasons = append(reasons, fmt.Sprintf("не удалось проверить право на бэкап: %v", err))
	} else if !allowed.Valid || allowed.Int64 != 1 {
		reasons = append(reasons, "у учётной записи нет права BACKUP DATABASE")
	}

	// Куда ляжет копия и увидит ли её Архикон — тоже до BACKUP, а не после.
	if staging, err := resolveStaging(ctx, db, cfg); err != nil {
		reasons = append(reasons, err.Error())
	} else if err := checkStagingVisible(staging); err != nil {
		reasons = append(reasons, err.Error())
	}

	if len(reasons) > 0 {
		return sdk.ProbeResult{Status: sdk.ProbeDegraded, Reasons: reasons}, nil
	}
	return sdk.ProbeResult{Status: sdk.ProbeOK}, nil
}

// Estimate возвращает верхнюю оценку по выделенному под базу месту.
// Копия обычно меньше (пустые страницы не пишутся), но pre-flight должен
// ошибаться в сторону осторожности.
func (s *Strategy) Estimate(ctx context.Context, conn sdk.ConnectionInfo) (sdk.EstimateSize, error) {
	cfg, err := parseConfig(conn)
	if err != nil {
		return sdk.EstimateSize{}, err
	}
	db, err := open(ctx, cfg, conn.Creds)
	if err != nil {
		return sdk.EstimateSize{}, err
	}
	defer func() { _ = db.Close() }()

	var pages sql.NullInt64
	if err := db.QueryRowContext(ctx,
		`SELECT SUM(CAST(size AS BIGINT)) FROM sys.master_files
		  WHERE database_id = DB_ID(@p1) AND type = 0`, cfg.Database).Scan(&pages); err != nil {
		return sdk.EstimateSize{}, fmt.Errorf("оценить размер базы %s: %w", cfg.Database, err)
	}
	if !pages.Valid {
		return sdk.EstimateSize{}, fmt.Errorf("база %s не видна в sys.master_files", cfg.Database)
	}

	// size в sys.master_files — страницы по 8 КБ. Копия сначала ложится на
	// диск SQL Server, потом уезжает в назначение: место нужно в обоих местах.
	bytes := pages.Int64 * 8192
	return sdk.EstimateSize{StagingBytes: bytes, FinalBytes: bytes}, nil
}

// Produce снимает копию в staging SQL Server и отдаёт её ядру: потоком, если
// ядро дало Writer, или файлом по его пути.
func (s *Strategy) Produce(
	ctx context.Context, conn sdk.ConnectionInfo, target sdk.ProduceTarget,
) (sdk.ProduceResult, error) {
	if (target.Writer == nil) == (target.LocalPath == "") {
		return sdk.ProduceResult{}, errors.New("ядро обязано дать ровно одно: поток или путь")
	}
	cfg, err := parseConfig(conn)
	if err != nil {
		return sdk.ProduceResult{}, err
	}
	db, err := open(ctx, cfg, conn.Creds)
	if err != nil {
		return sdk.ProduceResult{}, err
	}
	defer func() { _ = db.Close() }()

	staging, err := resolveStaging(ctx, db, cfg)
	if err != nil {
		return sdk.ProduceResult{}, err
	}

	// Копии, брошенные задачами, которых убили между BACKUP и заливкой
	// (v1.22, инв. 23). Staging могут делить базы и инстансы — решает возраст.
	sweepStaleStaging(staging.LocalPath, time.Now())

	name := stagingFileName(cfg.Database, time.Now())
	sqlSidePath := joinSQLPath(staging.SQLServerPath, name)
	localSidePath := filepath.Join(staging.LocalPath, name)

	stmt, err := buildBackupStatement(cfg.Database, sqlSidePath, cfg.Compression)
	if err != nil {
		return sdk.ProduceResult{}, err
	}
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return sdk.ProduceResult{}, fmt.Errorf("снять копию базы %s: %w", cfg.Database, withServerDetails(err))
	}
	// Файл на стороне SQL Server — временный: он не нужен, как только уехал в
	// назначение. Убираем и на успехе, и на сбое передачи (инв. 23).
	defer func() { _ = os.Remove(localSidePath) }()

	src, err := os.Open(localSidePath)
	if err != nil {
		return sdk.ProduceResult{}, fmt.Errorf("прочитать копию %s (виден ли staging SQL Server из Архикона?): %w", localSidePath, err)
	}
	defer func() { _ = src.Close() }()

	if target.Writer != nil {
		written, err := io.Copy(target.Writer, src)
		if err != nil {
			return sdk.ProduceResult{}, fmt.Errorf("передать копию базы %s: %w", cfg.Database, err)
		}
		return sdk.ProduceResult{BytesWritten: written}, nil
	}
	written, err := copyTo(src, target.LocalPath)
	if err != nil {
		return sdk.ProduceResult{}, err
	}
	return sdk.ProduceResult{BytesWritten: written}, nil
}

// ArtifactDir — куда ядру положить копию для проверки и восстановления: в
// staging, который видит SQL Server. Иначе RESTORE VERIFYONLY упрётся в путь,
// существующий только на машине Архикона.
func (s *Strategy) ArtifactDir(ctx context.Context, conn sdk.ConnectionInfo) (string, error) {
	cfg, err := parseConfig(conn)
	if err != nil {
		return "", err
	}
	if cfg.Staging.LocalPath != "" && cfg.Staging.SQLServerPath != "" {
		return cfg.Staging.LocalPath, nil
	}
	db, err := open(ctx, cfg, conn.Creds)
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	staging, err := resolveStaging(ctx, db, cfg)
	if err != nil {
		return "", err
	}
	return staging.LocalPath, nil
}

// ValidateRestorability — deep-проверка силами SQL Server. Артефакт ядро кладёт
// в каталог, названный ArtifactDir, — его SQL Server видит.
func (s *Strategy) ValidateRestorability(
	ctx context.Context, conn sdk.ConnectionInfo, artifact sdk.ArtifactSource,
) (bool, error) {
	if artifact.LocalPath == "" {
		return false, errors.New("RESTORE VERIFYONLY читает файл: ядро обязано сматериализовать артефакт")
	}
	cfg, err := parseConfig(conn)
	if err != nil {
		return false, err
	}
	db, err := open(ctx, cfg, conn.Creds)
	if err != nil {
		return false, err
	}
	defer func() { _ = db.Close() }()

	staging, err := resolveStaging(ctx, db, cfg)
	if err != nil {
		return false, err
	}
	stmt, err := buildVerifyStatement(sqlSideOf(staging, artifact.LocalPath))
	if err != nil {
		return false, err
	}
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		// Нет прав, файл не виден серверу, нет связи — проверить не смогли,
		// это ошибка вызова, а не приговор копии.
		if call, reason := isCallError(err); call {
			return false, fmt.Errorf("проверить копию не удалось (%s): %w", reason, withServerDetails(err))
		}
		// Остальное — ответ «эта копия не восстановима»: ядро переведёт точку
		// в не_подтверждена и поднимет алерт (инв. 21).
		return false, nil
	}
	return true, nil
}

// Restore восстанавливает копию в целевую базу и возвращает сырьё для
// классификации. Тип события (откат / форк / overwrite) определяет ядро
// (инв. 19): стратегия не знает, сама ли система эту копию снимала.
func (s *Strategy) Restore(
	ctx context.Context, conn sdk.ConnectionInfo, artifact sdk.ArtifactSource,
	targetDatabase string, mode string,
) (sdk.RestoreEvidence, error) {
	if artifact.LocalPath == "" {
		return sdk.RestoreEvidence{}, errors.New("RESTORE DATABASE читает файл: ядро обязано сматериализовать артефакт")
	}
	if mode != sdk.ModeSafeNewInstance && mode != sdk.ModeDestructiveOverwrite {
		return sdk.RestoreEvidence{}, fmt.Errorf("неизвестный режим восстановления %q", mode)
	}
	cfg, err := parseConfig(conn)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	db, err := open(ctx, serverLevel(cfg), conn.Creds)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	defer func() { _ = db.Close() }()

	staging, err := resolveStaging(ctx, db, cfg)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	sqlSidePath := sqlSideOf(staging, artifact.LocalPath)

	destructive := mode == sdk.ModeDestructiveOverwrite
	if !destructive {
		// Безопасный режим: на месте цели ничего быть не должно. Проверяем
		// сами — внятнее, чем разбирать отказ RESTORE.
		var exists int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sys.databases WHERE name = @p1`, targetDatabase).Scan(&exists); err != nil {
			return sdk.RestoreEvidence{}, fmt.Errorf("проверить базу %s: %w", targetDatabase, err)
		}
		if exists > 0 {
			return sdk.RestoreEvidence{}, fmt.Errorf(
				"база %s на сервере уже есть: затирание требует режима DESTRUCTIVE_OVERWRITE", targetDatabase)
		}
	}

	moves := cfg.Relocations
	if len(moves) == 0 {
		files, targetFiles, dataDir, logDir, err := readRelocationFacts(ctx, db, sqlSidePath, targetDatabase)
		if err != nil {
			return sdk.RestoreEvidence{}, err
		}
		moves = planRelocations(files, targetFiles, dataDir, logDir, targetDatabase)
	}

	stmt, err := buildRestoreStatement(targetDatabase, sqlSidePath, destructive, moves)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return sdk.RestoreEvidence{}, fmt.Errorf("восстановить базу %s: %w", targetDatabase, withServerDetails(err))
	}

	lineage, err := readFamilyGUID(ctx, db, targetDatabase)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	return sdk.RestoreEvidence{
		ActualCoordinate: coordinate(cfg, targetDatabase),
		LineageOnTarget:  lineage,
	}, nil
}

// ReadLineage — родословная базы. family_guid переживает restore и общий у
// оригинала со всеми копиями: он различает линии, а не экземпляры (§6.1).
func (s *Strategy) ReadLineage(ctx context.Context, conn sdk.ConnectionInfo) (string, error) {
	cfg, err := parseConfig(conn)
	if err != nil {
		return "", err
	}
	db, err := open(ctx, cfg, conn.Creds)
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()

	return readFamilyGUID(ctx, db, cfg.Database)
}

// ReadRestoreSignal — след восстановления мимо Архикона.
//
// Сигнал сильный, но не доказательство: msdb чистится администратором, и
// отсутствие записи ничего не опровергает (§6.1). Поэтому ядро использует его
// как повод спросить оператора, а не как решение.
func (s *Strategy) ReadRestoreSignal(ctx context.Context, conn sdk.ConnectionInfo) (sdk.RestoreSignal, error) {
	cfg, err := parseConfig(conn)
	if err != nil {
		return sdk.RestoreSignal{}, err
	}
	db, err := open(ctx, cfg, conn.Creds)
	if err != nil {
		return sdk.RestoreSignal{}, err
	}
	defer func() { _ = db.Close() }()

	var (
		restoreDate time.Time
		userName    sql.NullString
	)
	err = db.QueryRowContext(ctx,
		`SELECT TOP 1 restore_date, user_name
		   FROM msdb.dbo.restorehistory
		  WHERE destination_database_name = @p1
		  ORDER BY restore_date DESC`, cfg.Database).Scan(&restoreDate, &userName)
	if errors.Is(err, sql.ErrNoRows) {
		return sdk.RestoreSignal{Detected: false}, nil
	}
	if err != nil {
		return sdk.RestoreSignal{}, fmt.Errorf("прочитать историю восстановлений: %w", err)
	}
	return sdk.RestoreSignal{
		Detected: true,
		At:       restoreDate.Format(time.RFC3339),
		Source:   userName.String,
	}, nil
}

// Cleanup убирает временный файл. Зовётся ядром всегда, включая аварийный
// путь (инв. 23), поэтому «файла уже нет» — это успех, а не ошибка.
func (s *Strategy) Cleanup(_ context.Context, tempPath string) error {
	if tempPath == "" {
		return nil
	}
	if err := os.Remove(tempPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("убрать временный файл %s: %w", tempPath, err)
	}
	return nil
}

func readFamilyGUID(ctx context.Context, db *sql.DB, database string) (string, error) {
	var guid sql.NullString
	err := db.QueryRowContext(ctx,
		`SELECT CONVERT(NVARCHAR(36), family_guid)
		   FROM sys.database_recovery_status
		  WHERE database_id = DB_ID(@p1)`, database).Scan(&guid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("база %s не видна в sys.database_recovery_status", database)
	}
	if err != nil {
		return "", fmt.Errorf("прочитать родословную базы %s: %w", database, err)
	}
	return guid.String, nil
}

func parseConfig(conn sdk.ConnectionInfo) (Config, error) {
	var cfg Config
	if conn.ConnDB == "" {
		return cfg, errors.New("не задано подключение к СУБД")
	}
	if err := json.Unmarshal([]byte(conn.ConnDB), &cfg); err != nil {
		return cfg, fmt.Errorf("разобрать подключение к СУБД: %w", err)
	}
	if cfg.Server == "" || cfg.Database == "" {
		return cfg, errors.New("в подключении к СУБД не хватает сервера или имени базы")
	}
	return cfg, nil
}

func open(ctx context.Context, cfg Config, rawCreds []byte) (*sql.DB, error) {
	var creds Credentials
	if len(rawCreds) > 0 {
		if err := json.Unmarshal(rawCreds, &creds); err != nil {
			// Текст ошибки без содержимого: creds не должны утечь в лог.
			return nil, errors.New("не удалось разобрать учётные данные СУБД")
		}
	}

	db, err := sql.Open("sqlserver", dsn(cfg, creds))
	if err != nil {
		return nil, fmt.Errorf("подключиться к %s: %w", cfg.Server, err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("подключиться к %s: %w", cfg.Server, err)
	}
	return db, nil
}

// serverLevel — то же подключение, но к master. RESTORE поверх базы требует
// монопольного доступа, а сеанс, открытый в самой базе, держит её сам
// (ошибка 3102): затирание оригинала падало всегда.
func serverLevel(cfg Config) Config {
	cfg.Database = "master"
	return cfg
}

func coordinate(cfg Config, database string) string {
	if cfg.Port > 0 {
		return fmt.Sprintf("%s:%d/%s", cfg.Server, cfg.Port, database)
	}
	return fmt.Sprintf("%s/%s", cfg.Server, database)
}

func copyTo(src io.Reader, to string) (int64, error) {
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return 0, fmt.Errorf("создать %s: %w", to, err)
	}
	written, err := io.Copy(dst, src)
	if err != nil {
		_ = dst.Close()
		return 0, fmt.Errorf("перенести копию в %s: %w", to, err)
	}
	if err := dst.Close(); err != nil {
		return 0, fmt.Errorf("закрыть %s: %w", to, err)
	}
	return written, nil
}
