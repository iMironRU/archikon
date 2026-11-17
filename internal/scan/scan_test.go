package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

// Фрагмент реестра кластера в том виде, в каком его пишет платформа:
// вложенные списки в фигурных скобках, кластер первым.
const clusterRegistry = `{2,
{d7a5a4b0-3f2e-4c11-9d33-11aa22bb33cc,"Локальный кластер",1541,"SRV-1C",1,1560,0,0,0},
{4a1102cd-1111-2222-3333-444455556666,"Бухгалтерия","Бухгалтерия предприятия","MSSQLServer","SRV-SQL\SQLEXPRESS,1533","buh","archikon","","Provider=SQLOLEDB",0,0,0},
{0,00010101000000,00010101000000,"","",0},
{7c1e0000-1111-2222-3333-444455556666,"Зарплата","ЗУП","PostgreSQL","pg-srv","zup","archikon","","",0,0,0},
{5d2f0000-1111-2222-3333-444455556666,"Экзотика","","Oracle","ora-srv","exo","archikon","","",0,0,0}
}`

func TestParseClusterRegistry(t *testing.T) {
	cluster, err := ParseClusterRegistry(clusterRegistry)
	if err != nil {
		t.Fatal(err)
	}
	if cluster.Name != "Локальный кластер" || cluster.Port != 1541 || cluster.Server != "SRV-1C" {
		t.Fatalf("кластер разобран как %+v", cluster)
	}
	if len(cluster.Bases) != 3 {
		t.Fatalf("баз %d, ожидалось 3: %+v", len(cluster.Bases), cluster.Bases)
	}

	buh := cluster.Bases[0]
	if buh.Name != "Бухгалтерия" || buh.DBType != "MSSQLServer" ||
		buh.DBServer != `SRV-SQL\SQLEXPRESS,1533` || buh.DBName != "buh" {
		t.Fatalf("база разобрана как %+v", buh)
	}
}

// Реестр даёт то, что по инв. 10 положено узнавать от 1С: адрес СУБД и имя базы.
func TestClusterCandidates(t *testing.T) {
	cluster, err := ParseClusterRegistry(clusterRegistry)
	if err != nil {
		t.Fatal(err)
	}
	candidates := cluster.Candidates()

	// Oracle отсеян: бэкапить его мы не умеем и притворяться не будем.
	if len(candidates) != 2 {
		t.Fatalf("кандидатов %d, ожидалось 2: %+v", len(candidates), candidates)
	}

	buh := candidates[0]
	if buh.Engine != EngineMSSQL || buh.Kind != KindClientServer {
		t.Fatalf("кандидат %+v", buh)
	}
	if buh.Coordinate != `srv-sql\sqlexpress:1533/buh` {
		t.Fatalf("координата %q", buh.Coordinate)
	}
	// Идентификатор платформы сохраняем справочно, но своим ключом не делаем.
	if buh.PlatformID == "" {
		t.Fatal("uuid базы из реестра потерян")
	}

	zup := candidates[1]
	// Порт PostgreSQL по умолчанию — 5432, не 1433 (раньше координата PG
	// считалась по правилам MSSQL).
	if zup.Engine != EnginePostgreSQL || zup.Coordinate != "pg-srv:5432/zup" {
		t.Fatalf("кандидат %+v", zup)
	}
}

// Формат внутренний: не разобрали — отказ, а не «баз не найдено».
// Пустой инвентарь выглядит как «защищать нечего», и это опаснее ошибки.
func TestUnparsedRegistryIsAnError(t *testing.T) {
	if _, err := ParseClusterRegistry("совсем не тот формат"); !errors.Is(err, ErrRegistryUnparsed) {
		t.Fatalf("получено %v, ожидался ErrRegistryUnparsed", err)
	}

	dir := t.TempDir()
	regDir := filepath.Join(dir, "reg_1541")
	if err := os.MkdirAll(regDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDir, "1CV8Clst.lst"), []byte("мусор"), 0o640); err != nil {
		t.Fatal(err)
	}

	provider := &SrvInfoProvider{Roots: []string{dir}}
	if _, err := provider.Discover(context.Background()); !errors.Is(err, ErrRegistryUnparsed) {
		t.Fatalf("получено %v, ожидался ErrRegistryUnparsed", err)
	}
}

// Отсутствие сервера 1С на машине — не поломка.
func TestMissingSrvInfoIsNotAnError(t *testing.T) {
	provider := &SrvInfoProvider{Roots: []string{filepath.Join(t.TempDir(), "нет-такого")}}
	candidates, err := provider.Discover(context.Background())
	if err != nil {
		t.Fatalf("отсутствие каталога принято за ошибку: %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("кандидаты из ниоткуда: %+v", candidates)
	}
}

func TestSrvInfoProviderReadsRegistry(t *testing.T) {
	dir := t.TempDir()
	regDir := filepath.Join(dir, "reg_1541")
	if err := os.MkdirAll(regDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDir, "1CV8Clst.lst"), []byte(clusterRegistry), 0o640); err != nil {
		t.Fatal(err)
	}

	provider := &SrvInfoProvider{Roots: []string{dir}}
	candidates, err := provider.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 {
		t.Fatalf("кандидатов %d: %+v", len(candidates), candidates)
	}
}

const ibases = `[Бухгалтерия файловая]
Connect=File="D:\bases\buh";
ID=8f3b9a12-62b1-4c44-b67c-90141f215d22
OrderInList=1

[Бухгалтерия серверная]
Connect=Srvr="SRV-1C:1541";Ref="buh";
ID=9f3b9a12-62b1-4c44-b67c-90141f215d22

[Сломанная]
ID=af3b9a12-62b1-4c44-b67c-90141f215d22
`

func TestParseIBases(t *testing.T) {
	candidates := ParseIBases(ibases)
	if len(candidates) != 2 {
		t.Fatalf("кандидатов %d: %+v", len(candidates), candidates)
	}

	file := candidates[0]
	if file.Kind != KindFile || file.Coordinate != "d:/bases/buh" {
		t.Fatalf("файловая база: %+v", file)
	}
	if file.Path != `D:\bases\buh` {
		t.Fatalf("исходный путь потерян: %q", file.Path)
	}

	// Клиент знает адрес сервера ПРИЛОЖЕНИЙ, а не СУБД: движок отсюда
	// неизвестен, и координатой идентичности это быть не может.
	server := candidates[1]
	if server.Kind != KindClientServer || server.Engine != EngineNone {
		t.Fatalf("серверная база: %+v", server)
	}
	if !strings.HasPrefix(server.Coordinate, "1c://") {
		t.Fatalf("координата %q выдаёт себя за адрес СУБД", server.Coordinate)
	}
}

func TestV8iProviderReadsFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ibases.v8i")
	if err := os.WriteFile(path, []byte(ibases), 0o640); err != nil {
		t.Fatal(err)
	}

	provider := &V8iProvider{Files: []string{path}}
	candidates, err := provider.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 {
		t.Fatalf("кандидатов %d", len(candidates))
	}
}

// 1CEStart.cfg лежит в UTF-16LE с BOM — на этом легко споткнуться.
func TestReadCfgValuesUTF16(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "1CEStart.cfg")

	content := "CommonInfoBases=D:\\общие\\ibases.v8i\r\nCommonInfoBases=E:\\другие\\ibases.v8i\r\nOther=1\r\n"
	raw := []byte{0xFF, 0xFE}
	for _, unit := range utf16.Encode([]rune(content)) {
		raw = append(raw, byte(unit), byte(unit>>8))
	}
	if err := os.WriteFile(path, raw, 0o640); err != nil {
		t.Fatal(err)
	}

	values, err := ReadCfgValues(path, "CommonInfoBases")
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 2 || values[0] != `D:\общие\ibases.v8i` {
		t.Fatalf("значения %q", values)
	}
}

func TestReadCfgValuesMissingFile(t *testing.T) {
	values, err := ReadCfgValues(filepath.Join(t.TempDir(), "нет.cfg"), "CommonInfoBases")
	if err != nil || values != nil {
		t.Fatalf("значения %q (%v)", values, err)
	}
}

func TestFileWalkFindsDatabases(t *testing.T) {
	root := t.TempDir()
	buh := filepath.Join(root, "bases", "Бухгалтерия")
	zup := filepath.Join(root, "bases", "Зарплата")
	for _, dir := range []string{buh, zup} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, DatabaseFile), []byte("не настоящая база"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	// Посторонний файл базой не считается.
	if err := os.WriteFile(filepath.Join(root, "заметки.txt"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}

	provider := &FileWalkProvider{Roots: []string{root}}
	candidates, err := provider.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 {
		t.Fatalf("кандидатов %d: %+v", len(candidates), candidates)
	}
	for _, candidate := range candidates {
		if candidate.Kind != KindFile || candidate.Coordinate == "" {
			t.Fatalf("кандидат %+v", candidate)
		}
		// Координата — каталог: имя файла у всех файловых баз одинаковое.
		if strings.HasSuffix(candidate.Coordinate, strings.ToLower(DatabaseFile)) {
			t.Fatalf("координатой стал файл, а не каталог: %q", candidate.Coordinate)
		}
	}
}

func TestFileWalkRespectsDepth(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "a", "b", "c", "База")
	if err := os.MkdirAll(deep, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, DatabaseFile), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}

	shallow := &FileWalkProvider{Roots: []string{root}, MaxDepth: 2}
	candidates, err := shallow.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 0 {
		t.Fatalf("обход ушёл глубже предела: %+v", candidates)
	}

	full := &FileWalkProvider{Roots: []string{root}}
	candidates, err = full.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 {
		t.Fatalf("база не найдена без ограничения глубины: %+v", candidates)
	}
}

func TestNormalizeSQL(t *testing.T) {
	cases := []struct {
		server, database, want string
	}{
		{"SRV-SQL", "buh", "srv-sql:1433/buh"},
		{"srv-sql,1433", "BUH", "srv-sql:1433/buh"},
		{`SRV-SQL\SQLEXPRESS`, "buh", `srv-sql\sqlexpress:1433/buh`},
		{`SRV-SQL\SQLEXPRESS,1533`, "buh", `srv-sql\sqlexpress:1533/buh`},
		{".", "buh", "localhost:1433/buh"},
		{"(local)", "buh", "localhost:1433/buh"},
	}
	for _, c := range cases {
		if got := NormalizeSQL(c.server, c.database); got != c.want {
			t.Fatalf("NormalizeSQL(%q, %q) = %q, ожидалось %q", c.server, c.database, got, c.want)
		}
	}
}

// У PostgreSQL свой формат адреса в 1С (`host port=5433`) и свой порт по
// умолчанию; имя базы регистрозависимо. По правилам MSSQL координата PG-базы
// получилась бы с портом 1433 — и та же база на перескане выглядела бы другой.
func TestNormalizePG(t *testing.T) {
	cases := []struct {
		server, database, want string
	}{
		{"PG-SRV", "buh", "pg-srv:5432/buh"},
		{"pg-srv port=5433", "Buh", "pg-srv:5433/Buh"},
		{"localhost:5434", "buh", "localhost:5434/buh"},
		{"127.0.0.1", "buh", "localhost:5432/buh"},
	}
	for _, c := range cases {
		if got := NormalizePG(c.server, c.database); got != c.want {
			t.Fatalf("NormalizePG(%q, %q) = %q, ожидалось %q", c.server, c.database, got, c.want)
		}
	}
	if got := NormalizeDB(EnginePostgreSQL, "pg-srv", "buh"); got != "pg-srv:5432/buh" {
		t.Fatalf("NormalizeDB для PostgreSQL дал %q", got)
	}
	if got := NormalizeDB(EngineMSSQL, "srv", "buh"); got != "srv:1433/buh" {
		t.Fatalf("NormalizeDB для MSSQL дал %q", got)
	}
}

// Локальный адрес осмыслен только на хосте сервера 1С: подключаться по нему
// из другого сегмента нельзя, и оператору надо об этом сказать.
func TestAmbiguousHostFlagged(t *testing.T) {
	for _, server := range []string{".", "localhost", "(local)", "127.0.0.1", `.\SQLEXPRESS`} {
		if !IsAmbiguousHost(server) {
			t.Fatalf("адрес %q не помечен как локальный", server)
		}
	}
	if IsAmbiguousHost("SRV-SQL") {
		t.Fatal("обычный хост помечен как локальный")
	}
}

func TestNormalizePath(t *testing.T) {
	cases := []struct {
		in, want, form string
	}{
		{`D:\bases\Buh`, "d:/bases/buh", FormLocalPath},
		{`D:\bases\buh\`, "d:/bases/buh", FormLocalPath},
		{`\\SRV\share\buh`, "//srv/share/buh", FormUNC},
		{"/var/1c/buh", "/var/1c/buh", FormLocalPath},
	}
	for _, c := range cases {
		got, form := NormalizePath(c.in)
		if got != c.want || form != c.form {
			t.Fatalf("NormalizePath(%q) = %q/%s, ожидалось %q/%s", c.in, got, form, c.want, c.form)
		}
	}
}

// Одна база часто видна нескольким поставщикам; побеждает более достоверный.
func TestDedupePrefersReliableProvider(t *testing.T) {
	candidates := Dedupe([]Candidate{
		{Name: "Бухгалтерия (ярлык)", Coordinate: "d:/bases/buh", DiscoveredBy: ProviderV8i},
		{Name: "Бухгалтерия", Coordinate: "d:/bases/buh", DiscoveredBy: ProviderFileWalk},
		{Name: "Зарплата", Coordinate: "d:/bases/zup", DiscoveredBy: ProviderV8i},
	})
	if len(candidates) != 2 {
		t.Fatalf("кандидатов %d: %+v", len(candidates), candidates)
	}
	if candidates[0].DiscoveredBy != ProviderFileWalk {
		t.Fatalf("победил менее достоверный поставщик: %+v", candidates[0])
	}
}

// Отказ одного поставщика не отменяет остальных, но и не теряется.
func TestScanCollectsFailuresAndResults(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "База")
	if err := os.MkdirAll(base, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, DatabaseFile), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}

	regDir := filepath.Join(root, "srvinfo", "reg_1541")
	if err := os.MkdirAll(regDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDir, "1CV8Clst.lst"), []byte("мусор"), 0o640); err != nil {
		t.Fatal(err)
	}

	candidates, failures := Scan(context.Background(),
		&SrvInfoProvider{Roots: []string{filepath.Join(root, "srvinfo")}},
		&FileWalkProvider{Roots: []string{base}},
	)
	if len(candidates) != 1 {
		t.Fatalf("кандидатов %d: %+v", len(candidates), candidates)
	}
	if len(failures) != 1 || failures[ProviderSrvInfo] == nil {
		t.Fatalf("отказ поставщика потерян: %v", failures)
	}
}

// Ищем по расширению, а не по имени: имя файла базы можно поменять,
// расширение задаёт платформа.
func TestFileWalkMatchesByExtension(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Переименованная")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "buh_2026.1cd"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}

	candidates, err := (&FileWalkProvider{Roots: []string{root}}).Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].Name != "Переименованная" {
		t.Fatalf("кандидаты: %+v", candidates)
	}
}

// Служебные .1CD платформы (кэши клиента) — не базы. Найдено на живой машине:
// обход широкого корня иначе завёл бы десяток мусорных источников.
func TestFileWalkSkipsServiceArtifacts(t *testing.T) {
	root := t.TempDir()
	// Боевая база.
	real := filepath.Join(root, "Бухгалтерия")
	// Кэши, как их раскладывает клиент 1С.
	vrs := filepath.Join(root, "AppData", "Local", "1C", "1cv8", "guid-1", "sub", "vrs-cache")
	cgf := filepath.Join(root, "AppData", "Local", "1C", "1cv8", "guid-1", "cgf-cache")
	for _, d := range []string{real, vrs, cgf} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p string) {
		if err := os.WriteFile(p, []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(real, "1Cv8.1CD"))
	write(filepath.Join(vrs, "cache.1CD"))
	write(filepath.Join(cgf, "1Cv8.1CD"))

	candidates, err := (&FileWalkProvider{Roots: []string{root}}).Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].Name != "Бухгалтерия" {
		t.Fatalf("служебные кэши не отсеяны, найдено: %+v", candidates)
	}
}

// Основной реестр — 1CV8Clst.lst; устаревшая копия 1CV8Clsto.lst рядом не
// должна ни подменять его, ни добавлять «призраков» (найдено на живом
// кластере 8.3.27: новая база была только в основном файле).
func TestSrvInfoPrefersCurrentRegistry(t *testing.T) {
	root := t.TempDir()
	regDir := filepath.Join(root, "reg_1541")
	if err := os.MkdirAll(regDir, 0o750); err != nil {
		t.Fatal(err)
	}
	current := `{1,
{d7a5a4b0-3f2e-4c11-9d33-11aa22bb33cc,"Локальный кластер",1541,"SRV-1C",1,1560,0,0,0},
{b91af688-3f07-4970-92f7-99c0664b3043,"archikon_test","","MSSQLServer","localhost\SQL2022","archikon_test","onec_test","","",0}
}`
	stale := `{1,
{d7a5a4b0-3f2e-4c11-9d33-11aa22bb33cc,"Локальный кластер",1541,"SRV-1C",1,1560,0,0,0},
{4a1102cd-1111-2222-3333-444455556666,"удалённая","","MSSQLServer","SRV-SQL","old_buh","u","","",0}
}`
	if err := os.WriteFile(filepath.Join(regDir, "1CV8Clst.lst"), []byte(current), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDir, "1CV8Clsto.lst"), []byte(stale), 0o640); err != nil {
		t.Fatal(err)
	}
	found, err := (&SrvInfoProvider{Roots: []string{root}}).Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].DBName != "archikon_test" {
		t.Fatalf("найдено %+v — ожидалась одна archikon_test из основного реестра", found)
	}

	// Основного нет — берём копию: лучше устаревший список, чем никакого.
	if err := os.Remove(filepath.Join(regDir, "1CV8Clst.lst")); err != nil {
		t.Fatal(err)
	}
	found, err = (&SrvInfoProvider{Roots: []string{root}}).Discover(context.Background())
	if err != nil || len(found) != 1 || found[0].DBName != "old_buh" {
		t.Fatalf("без основного реестра копия не прочитана: %+v %v", found, err)
	}
}

// Хост реестра: «локальный» адрес СУБД разрешается им, а координата остаётся
// такой, какой её записала 1С, — иначе источники на живой установке
// переименовались бы и защита разъехалась (v1.31).
func TestShareHost(t *testing.T) {
	cases := []struct {
		root, want string
		ok         bool
	}{
		{`\\192.168.78.121\srvinfo`, "192.168.78.121", true},
		{`//srv-sql/srvinfo`, "srv-sql", true},
		{`\\srv-sql\srvinfo\`, "srv-sql", true},
		{`C:\Program Files\1cv8\srvinfo`, "", false},
		{``, "", false},
		{`\\`, "", false},
	}
	for _, c := range cases {
		got, ok := ShareHost(c.root)
		if got != c.want || ok != c.ok {
			t.Fatalf("ShareHost(%q) = %q %v, ожидалось %q %v", c.root, got, ok, c.want, c.ok)
		}
	}
}

func TestCandidatesForHost(t *testing.T) {
	registry := `{1,
{d7a5a4b0-3f2e-4c11-9d33-11aa22bb33cc,"Локальный кластер",1541,"SRV-1C",1,1560,0,0,0},
{b91af688-3f07-4970-92f7-99c0664b3044,"buh_local","","MSSQLServer","localhost","buh_local","","","",0},
{b91af688-3f07-4970-92f7-99c0664b3045,"buh_net","","MSSQLServer","WIN-JMPM","buh_net","","","",0}
}`
	cluster, err := ParseClusterRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	candidates := cluster.CandidatesForHost("192.168.78.121")
	if len(candidates) != 2 {
		t.Fatalf("кандидатов %d, ожидалось 2: %+v", len(candidates), candidates)
	}
	for _, c := range candidates {
		if c.RegistryHost != "192.168.78.121" {
			t.Fatalf("%s: хост реестра не записан", c.Coordinate)
		}
		// Координата — идентичность: она остаётся такой, какой её видит 1С.
		switch c.Name {
		case "buh_local":
			if c.Coordinate != "localhost:1433/buh_local" {
				t.Fatalf("координата локальной базы переписана: %s", c.Coordinate)
			}
		case "buh_net":
			if c.Coordinate != "win-jmpm:1433/buh_net" {
				t.Fatalf("координата сетевой базы изменилась: %s", c.Coordinate)
			}
		}
	}
	// Без хоста реестра (локальный каталог) поведение прежнее.
	plain := cluster.Candidates()
	for _, c := range plain {
		if c.RegistryHost != "" {
			t.Fatalf("%s: хост реестра появился без сети", c.Name)
		}
	}
}
