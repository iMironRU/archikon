package mssql

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	mssqldrv "github.com/microsoft/go-mssqldb"

	"github.com/archikon/archikon/pkg/sdk"
)

// COPY_ONLY — не украшение: без него BACKUP сбросит differential base и
// поломает чужую цепочку копий администратора.
func TestBackupStatementIsCopyOnlyAndChecked(t *testing.T) {
	got, err := buildBackupStatement("Бухгалтерия", `D:\backup\a.bak`, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"COPY_ONLY", "CHECKSUM", "BACKUP DATABASE [Бухгалтерия]", `N'D:\backup\a.bak'`} {
		if !strings.Contains(got, want) {
			t.Fatalf("в запросе нет %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "COMPRESSION") {
		t.Fatalf("сжатие включилось само:\n%s", got)
	}
}

func TestBackupStatementCompression(t *testing.T) {
	got, err := buildBackupStatement("buh", `D:\b.bak`, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "COMPRESSION") {
		t.Fatalf("сжатие не включилось:\n%s", got)
	}
}

// Имя базы приходит от 1С, то есть снаружи. Параметром его в BACKUP не
// передать — значит, экранирование единственная защита.
func TestIdentifiersAndLiteralsAreEscaped(t *testing.T) {
	const hostile = `buh] WITH INIT; DROP DATABASE [x`
	got, err := buildBackupStatement(hostile, `D:\it's\a.bak`, false)
	if err != nil {
		t.Fatal(err)
	}
	// Всё имя обязано остаться внутри одной пары скобок: закрывающая удвоена,
	// поэтому SQL Server прочитает его как идентификатор, а не как команды.
	const wantIdent = `[buh]] WITH INIT; DROP DATABASE [x]`
	if !strings.Contains(got, "BACKUP DATABASE "+wantIdent+" TO DISK") {
		t.Fatalf("имя базы вырвалось из скобок:\n%s", got)
	}
	if !strings.Contains(got, `N'D:\it''s\a.bak'`) {
		t.Fatalf("апостроф в пути не удвоен:\n%s", got)
	}
}

func TestUnsafeValuesRejected(t *testing.T) {
	cases := []struct{ name, db, path string }{
		{"перевод строки в имени", "buh\nDROP DATABASE x", `D:\a.bak`},
		{"нулевой байт в пути", "buh", "D:\\a.bak\x00"},
		{"пустое имя", "", `D:\a.bak`},
		{"пустой путь", "buh", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := buildBackupStatement(c.db, c.path, false)
			var unsafe *ErrUnsafeValue
			if !errors.As(err, &unsafe) {
				t.Fatalf("значение принято: %v", err)
			}
		})
	}
}

// REPLACE только при явном destructive-режиме: без него SQL Server сам не даст
// затереть базу другой родословной, и это ровно та защита, которую ядро
// выражает флагом режима.
func TestRestoreStatementReplaceOnlyWhenDestructive(t *testing.T) {
	safe, err := buildRestoreStatement("buh", `D:\a.bak`, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(safe, "REPLACE") {
		t.Fatalf("REPLACE в безопасном режиме:\n%s", safe)
	}

	destructive, err := buildRestoreStatement("buh", `D:\a.bak`, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(destructive, "REPLACE") {
		t.Fatalf("REPLACE не добавлен в destructive-режиме:\n%s", destructive)
	}
}

// Цепочек нет (инв. 3): восстановление одношаговое, промежуточных состояний
// быть не должно.
func TestRestoreStatementIsSingleStep(t *testing.T) {
	got, err := buildRestoreStatement("buh", `D:\a.bak`, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "NORECOVERY") {
		t.Fatalf("восстановление оставляет базу в промежуточном состоянии:\n%s", got)
	}
	if !strings.Contains(got, "RECOVERY") {
		t.Fatalf("нет явного RECOVERY:\n%s", got)
	}
}

func TestRestoreStatementRelocatesFiles(t *testing.T) {
	got, err := buildRestoreStatement("buh_copy", `D:\a.bak`, false, []FileRelocation{
		{LogicalName: "buh", TargetPath: `E:\data\buh_copy.mdf`},
		{LogicalName: "buh_log", TargetPath: `E:\log\buh_copy.ldf`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `MOVE N'buh' TO N'E:\data\buh_copy.mdf'`) ||
		!strings.Contains(got, `MOVE N'buh_log' TO N'E:\log\buh_copy.ldf'`) {
		t.Fatalf("файлы не переложены:\n%s", got)
	}
}

func TestVerifyStatementUsesChecksum(t *testing.T) {
	got, err := buildVerifyStatement(`D:\a.bak`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "RESTORE VERIFYONLY") || !strings.Contains(got, "CHECKSUM") {
		t.Fatalf("проверка не сверяет контрольные суммы:\n%s", got)
	}
}

// Манифест — договор с ядром: по нему ядро решает стейджить или лить потоком.
// Соврав здесь, стратегия ломает pre-flight, а не себя.
func TestManifestMatchesReality(t *testing.T) {
	m := New().Manifest()
	// Копию BACKUP DATABASE пишет в файл на стороне SQL Server, а из файла
	// стратегия отдаёт её ядру потоком — второго staging у ядра не нужно.
	if !m.SupportsStreaming {
		t.Fatal("файл копии отдаётся ядру потоком — манифест обязан это объявить")
	}
	if !m.VerifyRequiresFile || !m.RestoreRequiresFile {
		t.Fatal("RESTORE VERIFYONLY и RESTORE DATABASE читают файл, не поток")
	}
	if !m.ProvidesLineage {
		t.Fatal("family_guid доступен — родословная должна быть объявлена")
	}
	if m.ClassType != sdk.ClassPhysical || m.ConsistencyLevel != sdk.ConsistencyApplication {
		t.Fatalf("класс/консистентность = %s/%s", m.ClassType, m.ConsistencyLevel)
	}
}

// Пароль не должен всплыть ни в тексте ошибки, ни в отладочном выводе DSN.
func TestDSNKeepsPasswordInUserinfo(t *testing.T) {
	got := dsn(Config{Server: "SRV-SQL", Port: 1433, Database: "buh"},
		Credentials{User: "archikon", Password: "s3cr3t"})

	if !strings.HasPrefix(got, "sqlserver://archikon:") {
		t.Fatalf("учётка не в userinfo: %s", got)
	}
	if strings.Contains(got, "password=") {
		t.Fatalf("пароль уехал в параметры запроса: %s", got)
	}
	if !strings.Contains(got, "SRV-SQL:1433") || !strings.Contains(got, "database=buh") {
		t.Fatalf("адрес или база потерялись: %s", got)
	}
	if !strings.Contains(got, "connection+timeout=30") {
		t.Fatalf("нет таймаута подключения — зависшая СУБД удержит семафор источника: %s", got)
	}
}

func TestStagingFileNameIsSafe(t *testing.T) {
	got := stagingFileName(`Бухгалтерия ООО "Ромашка"`, time.Date(2026, 7, 14, 3, 0, 12, 0, time.UTC))
	if strings.ContainsAny(got, ` "'\/`) {
		t.Fatalf("во временном имени опасные символы: %s", got)
	}
	if !strings.HasSuffix(got, ".bak") || !strings.Contains(got, "20260714T030012Z") {
		t.Fatalf("имя временного файла = %s", got)
	}
}

// Два взгляда на одно место: Архикон читает файл по своему пути, SQL Server —
// по своему. Перевод между ними — обязанность стратегии.
func TestSQLSideOfTranslatesStagingPath(t *testing.T) {
	st := Staging{SQLServerPath: `D:\backup`, LocalPath: `\\SRV-SQL\backup`}

	got := sqlSideOf(st, `\\SRV-SQL\backup\a.bak`)
	if got != `D:\backup\a.bak` {
		t.Fatalf("перевод пути = %q, ожидался D:\\backup\\a.bak", got)
	}

	// Файл вне staging не переводим: лучше честный отказ сервера, чем
	// подставленный наугад чужой путь.
	outside := `C:\temp\a.bak`
	if got := sqlSideOf(st, outside); got != outside {
		t.Fatalf("путь вне staging переписан в %q", got)
	}
}

// Перевод путей не зависит от ОС, на которой работает Архикон: пути-то
// Windows-ные. Раньше здесь был filepath.Rel, и на darwin/linux тест падал.
func TestSQLSideOfPortable(t *testing.T) {
	st := Staging{SQLServerPath: `D:\backup`, LocalPath: `\\SRV-SQL\Backup`}
	cases := []struct{ local, want string }{
		// Регистр Windows не различает — и мы тоже.
		{`\\srv-sql\backup\a.bak`, `D:\backup\a.bak`},
		{`\\SRV-SQL\Backup`, `D:\backup`},
		// Похожий, но чужой каталог: префикс не должен «съесть» соседа.
		{`\\SRV-SQL\Backup2\a.bak`, `\\SRV-SQL\Backup2\a.bak`},
		// Путь вне staging отдаём как есть.
		{`D:\stage\a.bak`, `D:\stage\a.bak`},
	}
	for _, c := range cases {
		if got := sqlSideOf(st, c.local); got != c.want {
			t.Fatalf("sqlSideOf(%q) = %q, ожидалось %q", c.local, got, c.want)
		}
	}
}

func TestJoinSQLPathKeepsWindowsSeparators(t *testing.T) {
	if got := joinSQLPath(`D:\backup\`, "a.bak"); got != `D:\backup\a.bak` {
		t.Fatalf("склейка windows-пути = %q", got)
	}
	if got := joinSQLPath("/var/backup", "a.bak"); got != "/var/backup/a.bak" {
		t.Fatalf("склейка unix-пути = %q", got)
	}
}

func TestParseConfigRequiresServerAndDatabase(t *testing.T) {
	if _, err := parseConfig(sdk.ConnectionInfo{}); err == nil {
		t.Fatal("пустое подключение принято")
	}
	if _, err := parseConfig(sdk.ConnectionInfo{ConnDB: `{"server":"SRV"}`}); err == nil {
		t.Fatal("подключение без имени базы принято")
	}
	cfg, err := parseConfig(sdk.ConnectionInfo{
		ConnDB: `{"server":"SRV","port":1433,"database":"buh","staging":{"sql_server_path":"D:\\b","local_path":"\\\\SRV\\b"}}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database != "buh" || cfg.Staging.SQLServerPath != `D:\b` {
		t.Fatalf("подключение разобрано неверно: %+v", cfg)
	}
}

// Ядро зовёт Cleanup всегда, включая аварийный путь: «файла уже нет» — успех.
func TestCleanupIsIdempotent(t *testing.T) {
	s := New()
	if err := s.Cleanup(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Cleanup(t.Context(), "нет-такого-файла.bak"); err != nil {
		t.Fatalf("отсутствие временного файла принято за ошибку: %v", err)
	}
}

func TestProduceRefusesStreamTarget(t *testing.T) {
	_, err := New().Produce(t.Context(), sdk.ConnectionInfo{ConnDB: `{"server":"s","database":"d"}`}, sdk.ProduceTarget{})
	if err == nil {
		t.Fatal("стратегия согласилась писать в поток, которого не умеет")
	}
}

func TestStagingHalfSpecifiedRejected(t *testing.T) {
	// Наполовину заданный staging — ошибка настройки, а не повод угадывать
	// вторую половину. До сервера при этом не ходим.
	for _, st := range []Staging{{SQLServerPath: `D:\backup`}, {LocalPath: `\\srv\backup`}} {
		if _, err := resolveStaging(t.Context(), nil, Config{Staging: st}); err == nil {
			t.Fatalf("staging %+v принят", st)
		}
	}
	got, err := resolveStaging(t.Context(), nil, Config{Staging: Staging{SQLServerPath: `D:\b`, LocalPath: `\\srv\b`}})
	if err != nil || got.LocalPath != `\\srv\b` {
		t.Fatalf("заданный оператором staging не взят как есть: %+v %v", got, err)
	}
}

// Адрес приходит в формате 1С: `.\SQLEXPRESS`, `host,port`. Драйверу нужен
// экземпляр путём URL и порт через двоеточие — иначе подключение не встанет.
func TestDSNTranslatesPlatformAddress(t *testing.T) {
	cases := []struct {
		server string
		port   int
		want   string
	}{
		{`.\SQLEXPRESS`, 0, "sqlserver://localhost/SQLEXPRESS?"},
		{`(local)`, 0, "sqlserver://localhost?"},
		{`SRV-SQL\SQL2022,14330`, 0, "sqlserver://SRV-SQL:14330?"},
		{`SRV-SQL\SQL2022`, 1500, "sqlserver://SRV-SQL:1500?"},
		{`srv-sql`, 0, "sqlserver://srv-sql?"},
	}
	for _, tc := range cases {
		got := dsn(Config{Server: tc.server, Port: tc.port, Database: "buh"}, Credentials{})
		if !strings.HasPrefix(got, tc.want) {
			t.Fatalf("%q (порт %d) → %s, ожидалось начало %s", tc.server, tc.port, got, tc.want)
		}
	}
}

// Явный staging из настроек — без похода к серверу.
func TestArtifactDirFromExplicitStaging(t *testing.T) {
	dir, err := New().ArtifactDir(t.Context(), sdk.ConnectionInfo{
		ConnDB: `{"server":"srv","database":"buh","staging":{"sql_server_path":"D:\\b","local_path":"\\\\srv\\b"}}`,
	})
	if err != nil || dir != `\\srv\b` {
		t.Fatalf("каталог для артефакта %q (%v)", dir, err)
	}
}

// Рядом с оригиналом — новые файлы с именем цели; поверх существующей базы —
// её же файлы. Иначе RESTORE упрётся в открытые .mdf оригинала.
func TestPlanRelocations(t *testing.T) {
	files := []backupFile{{"buh", "D"}, {"buh_log", "L"}, {"buh_extra", "D"}}

	fresh := planRelocations(files, map[string]string{}, `D:\Data`, `E:\Log`, "buh_copy")
	want := []FileRelocation{
		{"buh", `D:\Data\buh_copy_buh.mdf`},
		{"buh_log", `E:\Log\buh_copy_buh_log.ldf`},
		{"buh_extra", `D:\Data\buh_copy_buh_extra.ndf`},
	}
	if !reflect.DeepEqual(fresh, want) {
		t.Fatalf("раскладка новой базы:\n%v\nожидалась:\n%v", fresh, want)
	}

	existing := map[string]string{"buh": `F:\buh.mdf`, "buh_log": `F:\buh_log.ldf`}
	over := planRelocations(files[:2], existing, `D:\Data`, `E:\Log`, "buh")
	if over[0].TargetPath != `F:\buh.mdf` || over[1].TargetPath != `F:\buh_log.ldf` {
		t.Fatalf("затирание разложило файлы мимо файлов цели: %v", over)
	}
}

// «Не могу проверить» ≠ «копия битая»: нет прав или файл не виден серверу —
// ошибка вызова; иначе неверный staging выглядел бы порчей всех копий.
func TestVerifyErrorClassification(t *testing.T) {
	cannotOpen := mssqldrv.Error{Number: 3013, All: []mssqldrv.Error{
		{Number: 3201, Message: "Cannot open backup device"}, {Number: 3013},
	}}
	if call, _ := isCallError(cannotOpen); !call {
		t.Fatal("недоступный серверу файл копии принят за порчу")
	}
	if call, _ := isCallError(mssqldrv.Error{Number: 262}); !call {
		t.Fatal("отсутствие права CREATE DATABASE принято за порчу")
	}
	if call, _ := isCallError(errors.New("connection reset")); !call {
		t.Fatal("обрыв сети принят за порчу")
	}
	corrupt := mssqldrv.Error{Number: 3013, All: []mssqldrv.Error{
		{Number: 3189, Message: "Damage to the backup set was detected"}, {Number: 3013},
	}}
	if call, _ := isCallError(corrupt); call {
		t.Fatal("повреждённая копия принята за сбой вызова — её никто не понизит")
	}
}

// Staging, который Архикон видит, но писать в него не может, — отказ на
// probe, а не после долгого BACKUP.
func TestStagingAccessProbe(t *testing.T) {
	dir := t.TempDir()
	if err := checkStagingVisible(Staging{SQLServerPath: dir, LocalPath: dir}); err != nil {
		t.Fatalf("доступный staging отвергнут: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("пробный файл не убран: %v", entries)
	}
	missing := filepath.Join(dir, "нет")
	if err := checkStagingVisible(Staging{SQLServerPath: missing, LocalPath: missing}); err == nil {
		t.Fatal("несуществующий staging принят")
	}
}
