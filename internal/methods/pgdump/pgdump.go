// Package pgdump — реализация метода `pg_dump`: логическая полная копия базы
// PostgreSQL официальными утилитами.
//
// Основание: archikon.md §8.1, design-doc §4.1, §0.1 (v1.4).
//
// Класс — Logical, консистентность — application: pg_dump снимает копию в
// одной транзакции с REPEATABLE READ, пользователи работают дальше (инв. 17).
// Формат — custom (`-Fc`): сжат, читается pg_restore выборочно и потоком.
//
// Родословной у базы PostgreSQL нет: OID пересоздаются при dump/restore,
// system identifier — про кластер (§6.1). Она равна native_id.
package pgdump

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/archikon/archikon/internal/onec"
	"github.com/archikon/archikon/pkg/sdk"
)

// Config — то, что ядро кладёт в ConnectionInfo.ConnDB: адрес и имя базы
// (observed, от 1С, инв. 10) плюс настройки метода оператора.
type Config struct {
	Server   string `json:"server"` // как пишет 1С: host, host port=5433, host:5433
	Port     int    `json:"port"`
	Database string `json:"database"`
	// PgBinDir — где лежат pg_dump/pg_restore. Пусто — ищем в PATH.
	PgBinDir string `json:"pg_bin_dir,omitempty"`
	// MaintenanceDB — к какой базе подключаться для CREATE/DROP DATABASE при
	// восстановлении. Пусто — postgres.
	MaintenanceDB string `json:"maintenance_db,omitempty"`
}

// Credentials — отдельная роль с правом читать базу целиком (мастер §14):
// pg_read_all_data (PG14+) для копии, CREATEDB — для восстановления.
type Credentials struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// connParams — куда подключаться, в разобранном виде.
type connParams struct {
	Host     string
	Port     int
	User     string
	Password string
}

var (
	// ErrInUse — к базе-цели подключены: пользователей не выгоняем (инв. 17).
	ErrInUse = errors.New("к базе-цели подключены сеансы: закройте их и повторите")
	// ErrTargetExists — база-цель уже есть, а режим не разрешает затирать.
	ErrTargetExists = errors.New("база-цель уже есть: затирание требует режима DESTRUCTIVE_OVERWRITE")
)

// Strategy — реализация контракта метода.
type Strategy struct{}

var _ sdk.MethodStrategy = (*Strategy)(nil)

func New() *Strategy { return &Strategy{} }

func (s *Strategy) Manifest() sdk.MethodManifest {
	return sdk.MethodManifest{
		ClassType:         sdk.ClassLogical,
		ConsistencyLevel:  sdk.ConsistencyApplication,
		SupportsStreaming: true, // pg_dump пишет в stdout, поток уходит в назначение
		Platform:          sdk.PlatformAny,
		ProvidesLineage:   false, // OID пересоздаются, внешней родословной нет (§6.1)
		// TODO(открытый вопрос, мастер §15): restore-детектор PostgreSQL на
		// уровне базы — pg_controldata кластерный; привязку к базе проверить
		// эмпирически. Пока сигнала не даём, а не выдумываем.
		ProvidesRestoreSignal: false,
		// verify читает архив потоком целиком (pg_restore в никуда) — файл не нужен.
		VerifyRequiresFile: false,
		// restore — из файла: ядро сверяет хеш всего артефакта до первой
		// записи в СУБД.
		RestoreRequiresFile: true,
		ManagedCompatible:   true, // pg_dump ходит по сети, доступ к ФС сервера не нужен
	}
}

func (s *Strategy) Probe(ctx context.Context, conn sdk.ConnectionInfo) (sdk.ProbeResult, error) {
	cfg, params, err := parse(conn)
	if err != nil {
		return sdk.ProbeResult{}, err
	}
	t, err := findTools(cfg.PgBinDir)
	if err != nil {
		return degraded(err.Error()), nil
	}

	db, err := connect(ctx, params, cfg.Database)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "3D000" {
			return sdk.ProbeResult{
				Status:  sdk.ProbeImpossible,
				Reasons: []string{fmt.Sprintf("база %q на сервере не найдена", cfg.Database)},
			}, nil
		}
		return degraded(fmt.Sprintf("нет соединения с СУБД: %v", err)), nil
	}
	defer func() { _ = db.Close(context.WithoutCancel(ctx)) }()

	var reasons []string

	// pg_dump младше сервера копию не снимет — узнать об этом надо до задачи.
	var versionNum int
	if err := db.QueryRow(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&versionNum); err != nil {
		return degraded(fmt.Sprintf("не узнать версию сервера: %v", err)), nil
	}
	if major, err := toolMajor(ctx, t.dump); err != nil {
		reasons = append(reasons, err.Error())
	} else if major < serverMajor(versionNum) {
		reasons = append(reasons, fmt.Sprintf(
			"pg_dump %d младше сервера %d — нужны утилиты PostgreSQL %d или новее", major, serverMajor(versionNum), serverMajor(versionNum)))
	}

	// Прочитать базу целиком: суперпользователь, член pg_read_all_data
	// (PG14+) или владелец базы. Иначе pg_dump упадёт на первой чужой таблице.
	canRead, err := canReadAll(ctx, db, versionNum, cfg.Database)
	if err != nil {
		reasons = append(reasons, fmt.Sprintf("не удалось проверить права: %v", err))
	} else if !canRead {
		reasons = append(reasons, "роли не хватает прав прочитать базу целиком: нужна pg_read_all_data (PG14+), суперпользователь или владелец базы")
	}

	if len(reasons) > 0 {
		return sdk.ProbeResult{Status: sdk.ProbeDegraded, Reasons: reasons}, nil
	}
	return sdk.ProbeResult{Status: sdk.ProbeOK}, nil
}

func canReadAll(ctx context.Context, db *pgx.Conn, versionNum int, database string) (bool, error) {
	query := `SELECT r.rolsuper OR d.datdba = r.oid
	            FROM pg_roles r, pg_database d
	           WHERE r.rolname = current_user AND d.datname = $1`
	if versionNum >= 140000 {
		query = `SELECT r.rolsuper OR d.datdba = r.oid OR pg_has_role(current_user, 'pg_read_all_data', 'MEMBER')
		           FROM pg_roles r, pg_database d
		          WHERE r.rolname = current_user AND d.datname = $1`
	}
	var ok bool
	err := db.QueryRow(ctx, query, database).Scan(&ok)
	return ok, err
}

// Estimate — размер базы на сервере. Архив custom сжат и обычно заметно
// меньше, но pre-flight должен ошибаться в сторону осторожности.
func (s *Strategy) Estimate(ctx context.Context, conn sdk.ConnectionInfo) (sdk.EstimateSize, error) {
	cfg, params, err := parse(conn)
	if err != nil {
		return sdk.EstimateSize{}, err
	}
	db, err := connect(ctx, params, cfg.Database)
	if err != nil {
		return sdk.EstimateSize{}, err
	}
	defer func() { _ = db.Close(context.WithoutCancel(ctx)) }()

	var size int64
	if err := db.QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&size); err != nil {
		return sdk.EstimateSize{}, fmt.Errorf("оценить размер базы %s: %w", cfg.Database, err)
	}
	return sdk.EstimateSize{StagingBytes: size, FinalBytes: size}, nil
}

// Produce снимает копию: pg_dump пишет архив прямо в поток ядра (или в файл
// staging, если назначение потока не принимает).
func (s *Strategy) Produce(
	ctx context.Context, conn sdk.ConnectionInfo, target sdk.ProduceTarget,
) (sdk.ProduceResult, error) {
	if (target.Writer == nil) == (target.LocalPath == "") {
		return sdk.ProduceResult{}, errors.New("ядро обязано дать ровно одно: поток или путь")
	}
	cfg, params, err := parse(conn)
	if err != nil {
		return sdk.ProduceResult{}, err
	}
	t, err := findTools(cfg.PgBinDir)
	if err != nil {
		return sdk.ProduceResult{}, err
	}

	args := dumpArgs()
	var counter *countingWriter
	if target.Writer != nil {
		counter = &countingWriter{w: target.Writer}
	} else {
		args = append(args, "--file="+target.LocalPath)
	}
	cmd := command(ctx, t.dump, params, cfg.Database, args...)
	stderr := newTail()
	cmd.Stderr = stderr
	if counter != nil {
		cmd.Stdout = counter
	}
	if err := cmd.Run(); err != nil {
		return sdk.ProduceResult{}, toolError(fmt.Sprintf("снять копию базы %s", cfg.Database), err, stderr)
	}

	if counter != nil {
		return sdk.ProduceResult{BytesWritten: counter.n}, nil
	}
	info, err := os.Stat(target.LocalPath)
	if err != nil {
		return sdk.ProduceResult{}, fmt.Errorf("прочитать снятую копию: %w", err)
	}
	return sdk.ProduceResult{BytesWritten: info.Size()}, nil
}

// dumpArgs — аргументы pg_dump. Без подключения и секретов: они в окружении.
//
// --lock-wait-timeout: pg_dump берёт ACCESS SHARE на таблицы и пользователям
// не мешает, но сам может встать за чужим DDL. Ждать бесконечно — держать
// семафор источника (инв. 22); лучше отказать и повторить в следующий слот.
func dumpArgs() []string {
	return []string{"--format=custom", "--no-password", "--lock-wait-timeout=60s"}
}

// ValidateRestorability — проверка архива целиком: pg_restore разбирает его и
// выводит скрипт восстановления в никуда. Так прочитывается и распаковывается
// каждый блок данных — оборванный или испорченный архив не пройдёт.
//
// Это не восстановление в живую СУБД: проверку выполняет утилита, базу она не
// трогает и подключения не требует.
func (s *Strategy) ValidateRestorability(
	ctx context.Context, conn sdk.ConnectionInfo, artifact sdk.ArtifactSource,
) (bool, error) {
	cfg, _, err := parse(conn)
	if err != nil {
		return false, err
	}
	t, err := findTools(cfg.PgBinDir)
	if err != nil {
		return false, err
	}

	r, closeR, err := openArtifact(artifact)
	if err != nil {
		return false, err
	}
	defer closeR()

	recorder := &readRecorder{r: r}
	cmd := exec.CommandContext(ctx, t.restore, "--file="+os.DevNull)
	cmd.Stdin = recorder
	stderr := newTail()
	cmd.Stderr = stderr
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	if recorder.err != nil {
		// Оборвалось чтение — транспорт или расшифровка. Что это было,
		// решает ядро (оно сверит хеш).
		return false, recorder.err
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// Утилита дочитала, что смогла, и отказалась — архив не восстановим.
		return false, nil
	}
	return false, toolError("запустить pg_restore", err, stderr)
}

// Restore восстанавливает копию в базу target на сервере источника.
//
// Порядок такой, чтобы цель ни на миг не осталась без базы:
//  1. копия восстанавливается во временную базу (одной транзакцией);
//  2. безопасный режим — временная переименовывается в цель (цели быть не
//     должно); затирание — цель отодвигается, временная встаёт на её место,
//     прежняя удаляется. К цели не должно быть подключений (инв. 17).
func (s *Strategy) Restore(
	ctx context.Context, conn sdk.ConnectionInfo, artifact sdk.ArtifactSource,
	target string, mode string,
) (sdk.RestoreEvidence, error) {
	if artifact.LocalPath == "" {
		return sdk.RestoreEvidence{}, errors.New("восстановление читает файл: ядро обязано сматериализовать артефакт")
	}
	if mode != sdk.ModeSafeNewInstance && mode != sdk.ModeDestructiveOverwrite {
		return sdk.RestoreEvidence{}, fmt.Errorf("неизвестный режим восстановления %q", mode)
	}
	if strings.TrimSpace(target) == "" {
		return sdk.RestoreEvidence{}, errors.New("не задано имя базы-цели")
	}
	cfg, params, err := parse(conn)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	t, err := findTools(cfg.PgBinDir)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	// Версию утилиты сверяем до первой записи в СУБД: иначе отказ придёт, когда
	// временная база уже создана и восстановление наполовину прошло.
	if err := ensureRestoreTool(ctx, t.restore, artifact.LocalPath); err != nil {
		return sdk.RestoreEvidence{}, err
	}

	admin, err := connect(ctx, params, cfg.maintenanceDB())
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	defer func() { _ = admin.Close(context.WithoutCancel(ctx)) }()

	targetExists, err := databaseExists(ctx, admin, target)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}
	destructive := mode == sdk.ModeDestructiveOverwrite
	if targetExists && !destructive {
		return sdk.RestoreEvidence{}, fmt.Errorf("%w (%s)", ErrTargetExists, target)
	}
	if targetExists {
		if err := assertNoSessions(ctx, admin, target); err != nil {
			return sdk.RestoreEvidence{}, err
		}
	}

	// Свойства новой базы — как у исходной (кодировка, локаль): для 1С от них
	// зависит порядок сортировки. Исходной уже нет — как у затираемой цели.
	like := cfg.Database
	if exists, err := databaseExists(ctx, admin, like); err != nil {
		return sdk.RestoreEvidence{}, err
	} else if !exists {
		like = target
	}
	props, err := readProps(ctx, admin, like)
	if err != nil {
		return sdk.RestoreEvidence{}, err
	}

	temp := "archikon_restore_" + randomSuffix()
	if _, err := admin.Exec(ctx, createDatabaseSQL(temp, props)); err != nil {
		return sdk.RestoreEvidence{}, fmt.Errorf("создать временную базу для восстановления: %w", err)
	}
	dropTemp := func() {
		_, _ = admin.Exec(context.WithoutCancel(ctx), "DROP DATABASE IF EXISTS "+quoteIdent(temp))
	}

	cmd := command(ctx, t.restore, params, temp,
		"--no-password", "--exit-on-error", "--single-transaction", "--dbname="+temp, artifact.LocalPath)
	stderr := newTail()
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		dropTemp()
		return sdk.RestoreEvidence{}, toolError(fmt.Sprintf("восстановить копию в %s", target), err, stderr)
	}

	if err := swapIn(ctx, admin, temp, target, targetExists); err != nil {
		dropTemp()
		return sdk.RestoreEvidence{}, err
	}
	return sdk.RestoreEvidence{ActualCoordinate: coordinate(params, target)}, nil
}

// swapIn ставит восстановленную базу на место цели.
func swapIn(ctx context.Context, admin *pgx.Conn, temp, target string, targetExists bool) error {
	if !targetExists {
		if _, err := admin.Exec(ctx, "ALTER DATABASE "+quoteIdent(temp)+" RENAME TO "+quoteIdent(target)); err != nil {
			return fmt.Errorf("поставить восстановленную базу на место %s: %w", target, err)
		}
		return nil
	}
	// Сеанс мог открыться, пока шло восстановление: проверяем ещё раз.
	if err := assertNoSessions(ctx, admin, target); err != nil {
		return err
	}
	old := "archikon_replaced_" + randomSuffix()
	if _, err := admin.Exec(ctx, "ALTER DATABASE "+quoteIdent(target)+" RENAME TO "+quoteIdent(old)); err != nil {
		return fmt.Errorf("%w: %v", ErrInUse, err)
	}
	if _, err := admin.Exec(ctx, "ALTER DATABASE "+quoteIdent(temp)+" RENAME TO "+quoteIdent(target)); err != nil {
		// Возвращаем прежнюю базу на место: лучше старая целая, чем никакая.
		_, _ = admin.Exec(context.WithoutCancel(ctx), "ALTER DATABASE "+quoteIdent(old)+" RENAME TO "+quoteIdent(target))
		return fmt.Errorf("поставить восстановленную базу на место %s: %w", target, err)
	}
	// Затирание и было заказано (DESTRUCTIVE_OVERWRITE). Не удалилась
	// прежняя — восстановление всё равно состоялось.
	_, _ = admin.Exec(context.WithoutCancel(ctx), "DROP DATABASE IF EXISTS "+quoteIdent(old))
	return nil
}

// ReadLineage: внешней родословной у базы PostgreSQL нет (§6.1) — она равна
// native_id.
func (s *Strategy) ReadLineage(context.Context, sdk.ConnectionInfo) (string, error) { return "", nil }

// ReadRestoreSignal: детектор не определён (мастер §15) — сигнала нет.
func (s *Strategy) ReadRestoreSignal(context.Context, sdk.ConnectionInfo) (sdk.RestoreSignal, error) {
	return sdk.RestoreSignal{}, nil
}

// Cleanup убирает временный файл. Зовётся всегда (инв. 23).
func (s *Strategy) Cleanup(_ context.Context, tempPath string) error {
	if tempPath == "" {
		return nil
	}
	if err := os.Remove(tempPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("убрать временный файл %s: %w", tempPath, err)
	}
	return nil
}

func degraded(reason string) sdk.ProbeResult {
	return sdk.ProbeResult{Status: sdk.ProbeDegraded, Reasons: []string{reason}}
}

func parse(conn sdk.ConnectionInfo) (Config, connParams, error) {
	var cfg Config
	if conn.ConnDB == "" {
		return cfg, connParams{}, errors.New("не задано подключение к СУБД")
	}
	if err := json.Unmarshal([]byte(conn.ConnDB), &cfg); err != nil {
		return cfg, connParams{}, fmt.Errorf("разобрать подключение к СУБД: %w", err)
	}
	if cfg.Server == "" || cfg.Database == "" {
		return cfg, connParams{}, errors.New("в подключении к СУБД не хватает сервера или имени базы")
	}

	host, port := onec.SplitPGServer(cfg.Server)
	if onec.IsLoopbackHost(host) {
		host = "localhost"
	}
	params := connParams{Host: host, Port: 5432}
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil {
			return cfg, connParams{}, fmt.Errorf("порт PostgreSQL %q: %w", port, err)
		}
		params.Port = p
	}
	if cfg.Port > 0 {
		params.Port = cfg.Port
	}
	if len(conn.Creds) > 0 {
		var creds Credentials
		if err := json.Unmarshal(conn.Creds, &creds); err != nil {
			// Без содержимого: креды не должны утечь в лог.
			return cfg, connParams{}, errors.New("не удалось разобрать учётные данные СУБД")
		}
		params.User, params.Password = creds.User, creds.Password
	}
	return cfg, params, nil
}

func (c Config) maintenanceDB() string {
	if c.MaintenanceDB != "" {
		return c.MaintenanceDB
	}
	return "postgres"
}

// connect открывает служебное подключение. Пароль — полем конфигурации, а не
// строкой подключения: в тексте ошибок драйвера он не появится.
func connect(ctx context.Context, p connParams, database string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(fmt.Sprintf("host=%s port=%d dbname=%s connect_timeout=30 sslmode=prefer application_name=archikon",
		kv(p.Host), p.Port, kv(database)))
	if err != nil {
		return nil, fmt.Errorf("подключение к PostgreSQL: %w", err)
	}
	cfg.User, cfg.Password = p.User, p.Password
	db, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("подключиться к %s:%d/%s: %w", p.Host, p.Port, database, err)
	}
	return db, nil
}

// kv — значение для строки подключения libpq: в кавычках, с экранированием.
func kv(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

func databaseExists(ctx context.Context, db *pgx.Conn, name string) (bool, error) {
	var exists bool
	if err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists); err != nil {
		return false, fmt.Errorf("проверить базу %s: %w", name, err)
	}
	return exists, nil
}

func assertNoSessions(ctx context.Context, db *pgx.Conn, name string) error {
	var sessions int
	if err := db.QueryRow(ctx,
		`SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name).Scan(&sessions); err != nil {
		return fmt.Errorf("проверить сеансы базы %s: %w", name, err)
	}
	if sessions > 0 {
		return fmt.Errorf("%w (%s: %d)", ErrInUse, name, sessions)
	}
	return nil
}

// dbProps — свойства базы, от которых зависит поведение 1С.
//
// Владелец — тоже: с PostgreSQL 15 схема public принадлежит владельцу базы, и
// без него pg_restore не сможет отдать объекты их владельцу (ALTER … OWNER TO
// требует у нового владельца права CREATE в схеме). Восстановленная база
// получает того же владельца, что исходная, — как её и создавала 1С.
type dbProps struct {
	Encoding, Collate, CType, Owner string
}

func readProps(ctx context.Context, db *pgx.Conn, name string) (dbProps, error) {
	var p dbProps
	err := db.QueryRow(ctx,
		`SELECT pg_encoding_to_char(encoding), datcollate, datctype, pg_get_userbyid(datdba)
		   FROM pg_database WHERE datname = $1`, name,
	).Scan(&p.Encoding, &p.Collate, &p.CType, &p.Owner)
	if errors.Is(err, pgx.ErrNoRows) {
		// Ни исходной, ни цели нет — свойства берёт сервер по умолчанию.
		return dbProps{}, nil
	}
	if err != nil {
		return dbProps{}, fmt.Errorf("прочитать свойства базы %s: %w", name, err)
	}
	return p, nil
}

// createDatabaseSQL — CREATE DATABASE с теми же кодировкой и локалью. Из
// template0: копия приносит свои объекты, template1 мог бы добавить чужие.
func createDatabaseSQL(name string, p dbProps) string {
	stmt := "CREATE DATABASE " + quoteIdent(name) + " TEMPLATE template0"
	if p.Owner != "" {
		// Роль восстановления должна уметь стать этим владельцем (быть членом
		// его роли) — иначе отказ здесь, внятный и до записи данных.
		stmt += " OWNER " + quoteIdent(p.Owner)
	}
	if p.Encoding != "" {
		stmt += " ENCODING " + quoteLiteral(p.Encoding)
	}
	if p.Collate != "" {
		stmt += " LC_COLLATE " + quoteLiteral(p.Collate)
	}
	if p.CType != "" {
		stmt += " LC_CTYPE " + quoteLiteral(p.CType)
	}
	return stmt
}

func quoteIdent(s string) string { return pgx.Identifier{s}.Sanitize() }

func quoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func coordinate(p connParams, database string) string {
	return fmt.Sprintf("%s:%d/%s", p.Host, p.Port, database)
}

func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func openArtifact(artifact sdk.ArtifactSource) (io.Reader, func(), error) {
	switch {
	case artifact.Reader != nil:
		return artifact.Reader, func() {}, nil
	case artifact.LocalPath != "":
		file, err := os.Open(artifact.LocalPath)
		if err != nil {
			return nil, nil, fmt.Errorf("открыть копию %s: %w", artifact.LocalPath, err)
		}
		return file, func() { _ = file.Close() }, nil
	default:
		return nil, nil, errors.New("ядро не дало артефакт ни потоком, ни путём")
	}
}
