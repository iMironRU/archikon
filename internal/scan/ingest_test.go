package scan

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/archikon/archikon/internal/onec"
	"github.com/archikon/archikon/internal/store"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mssqlCandidate(name, coordinate, server, dbName string) Candidate {
	return Candidate{
		Name:           name,
		Kind:           KindClientServer,
		Engine:         EngineMSSQL,
		Coordinate:     coordinate,
		CoordinateForm: FormSQL,
		DBServer:       server,
		DBName:         dbName,
		DiscoveredBy:   ProviderSrvInfo,
	}
}

func fileCandidate(name, coordinate, path string) Candidate {
	return Candidate{
		Name:           name,
		Kind:           KindFile,
		Engine:         EngineNone,
		Coordinate:     coordinate,
		CoordinateForm: FormLocalPath,
		Path:           path,
		DiscoveredBy:   ProviderFileWalk,
	}
}

func sourceField(t *testing.T, db *sql.DB, sourceID, column string) string {
	t.Helper()
	var value sql.NullString
	if err := db.QueryRow(
		`SELECT `+column+` FROM R_Sources WHERE native_id = ?`, sourceID).Scan(&value); err != nil {
		t.Fatalf("прочитать %s источника %s: %v", column, sourceID, err)
	}
	return value.String
}

func countRows(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Новая база: сканер нашёл незнакомую координату → присвоен native_id (инв. 6).
func TestIngestNewClientServer(t *testing.T) {
	db := openDB(t)
	candidate := mssqlCandidate("Бухгалтерия", "srv-sql:1433/buh", "SRV-SQL", "buh")

	result, err := Ingest(context.Background(), db, candidate, "family-guid-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeNew || result.SourceID == "" {
		t.Fatalf("итог %+v", result)
	}

	// Идентичность наша, не заимствованная у платформы.
	if sourceField(t, db, result.SourceID, "engine") != EngineMSSQL {
		t.Fatal("движок не записан")
	}
	if sourceField(t, db, result.SourceID, "lineage_fingerprint") != "family-guid-1" {
		t.Fatal("родословная не записана")
	}
	// Координата привязана и попала в историю.
	if countRows(t, db, `SELECT COUNT(*) FROM S_CoordinateBindings WHERE native_id=?`, result.SourceID) != 1 {
		t.Fatal("координата не привязана")
	}
	if countRows(t, db, `SELECT COUNT(*) FROM S_CoordinateHistory WHERE native_id=?`, result.SourceID) != 1 {
		t.Fatal("координата не попала в историю")
	}
}

// Повторный скан той же базы: координата знакома, отпечаток совпал → штатно.
func TestIngestKnownCoordinate(t *testing.T) {
	db := openDB(t)
	candidate := mssqlCandidate("Бухгалтерия", "srv-sql:1433/buh", "SRV-SQL", "buh")

	first, err := Ingest(context.Background(), db, candidate, "family-guid-1", "")
	if err != nil {
		t.Fatal(err)
	}
	// База была помечена пропавшей — скан должен вернуть её в OK.
	mustExec(t, db, `UPDATE R_Sources SET status='LOST' WHERE native_id=?`, first.SourceID)

	second, err := Ingest(context.Background(), db, candidate, "family-guid-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if second.Outcome != OutcomeKnown || second.SourceID != first.SourceID {
		t.Fatalf("итог %+v, ожидалась та же база", second)
	}
	if sourceField(t, db, first.SourceID, "status") != "OK" {
		t.Fatal("пропавшая база не вернулась в OK при повторном обнаружении")
	}
	// Второго источника не завелось.
	if countRows(t, db, `SELECT COUNT(*) FROM R_Sources`) != 1 {
		t.Fatal("повторный скан завёл лишний источник")
	}
}

// Та же родословная на другой живой координате → КОПИЯ (инв. 9): паркуется,
// заводится вопрос оператору, поднимается governance-алерт.
func TestIngestCopyDetected(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	original, err := Ingest(ctx, db,
		mssqlCandidate("Бухгалтерия", "srv-sql:1433/buh", "SRV-SQL", "buh"), "family-guid-1", "")
	if err != nil {
		t.Fatal(err)
	}

	// Та же родословная всплыла на тестовом сервере — оригинал жив на своём месте.
	copyResult, err := Ingest(ctx, db,
		mssqlCandidate("Бухгалтерия (тест)", "test-sql:1433/buh_test", "TEST-SQL", "buh_test"),
		"family-guid-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if copyResult.Outcome != OutcomeCopy || copyResult.SourceID == original.SourceID {
		t.Fatalf("итог %+v", copyResult)
	}

	// Копия припаркована и не бэкапится.
	if role := sourceField(t, db, copyResult.SourceID, "role"); role != "COPY" {
		t.Fatalf("роль копии %s", role)
	}
	if status := sourceField(t, db, copyResult.SourceID, "status"); status != "PARKED" {
		t.Fatalf("статус копии %s", status)
	}
	// Координата копии НЕ привязана: привязку ставит решение оператора.
	if countRows(t, db, `SELECT COUNT(*) FROM S_CoordinateBindings WHERE native_id=?`, copyResult.SourceID) != 0 {
		t.Fatal("координата копии привязана до решения оператора")
	}
	// Вопрос оператору заведён.
	if countRows(t, db,
		`SELECT COUNT(*) FROM D_LineageRecognitions WHERE source_ref=? AND operator_decision='PENDING'`,
		copyResult.SourceID) != 1 {
		t.Fatal("вопрос о копии не заведён")
	}
	// Governance-факт: копия защищаемых данных там, где её не было.
	if countRows(t, db, `SELECT COUNT(*) FROM D_Alerts WHERE alert_class='GOVERNANCE'`) == 0 {
		t.Fatal("обнаружение копии не породило governance-алерт")
	}
}

// Та же родословная, но прежняя координата исчезла → ПЕРЕЕЗД, а не копия.
// Отличие от копии — жив ли носитель на своём месте (§5.3).
func TestIngestMovedNotCopy(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	original, err := Ingest(ctx, db,
		mssqlCandidate("Бухгалтерия", "srv-sql:1433/buh", "SRV-SQL", "buh"), "family-guid-1", "")
	if err != nil {
		t.Fatal(err)
	}
	// Граница «переезд vs копия» проходит по одному признаку: жив ли носитель
	// родословной на своей координате (§5.3). «Живой» = статус ≠ ABSORBED;
	// DEGRADED и LOST по документу тоже живые, иначе исход зависел бы от
	// таймингов скана. Значит, переезд распознаётся, только когда прежний
	// экземпляр закрыт осознанно (ABSORBED) — тогда та же родословная на новом
	// месте это продолжение линии, а не сосуществующая копия.
	mustExec(t, db, `UPDATE R_Sources SET status='ABSORBED' WHERE native_id=?`, original.SourceID)

	moved, err := Ingest(ctx, db,
		mssqlCandidate("Бухгалтерия", "srv2-sql:1433/buh", "SRV2-SQL", "buh"), "family-guid-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if moved.Outcome != OutcomeMoved || moved.SourceID != original.SourceID {
		t.Fatalf("итог %+v, ожидался переезд той же линии", moved)
	}

	// Координата обновлена, прежняя закрыта в истории.
	if coord := sourceField(t, db, original.SourceID, "normalized_coordinate"); coord != "srv2-sql:1433/buh" {
		t.Fatalf("координата не обновлена: %s", coord)
	}
	if countRows(t, db,
		`SELECT COUNT(*) FROM S_CoordinateHistory WHERE native_id=? AND observed_to IS NULL`,
		original.SourceID) != 1 {
		t.Fatal("должна быть ровно одна открытая координата после переезда")
	}
	// Инфо-алерт о дрейфе, не операционный.
	if countRows(t, db, `SELECT COUNT(*) FROM D_Alerts WHERE alert_class='INFO' AND alert_type='COORDINATE_DRIFT'`) != 1 {
		t.Fatal("переезд не отмечен инфо-алертом")
	}
}

// Знакомую координату заняла чужая родословная → OVERWRITE: прежний источник
// вытеснен, его точки живы, громкий governance-алерт (§5.3).
func TestIngestOverwrite(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	victim, err := Ingest(ctx, db,
		mssqlCandidate("Бухгалтерия", "srv-sql:1433/buh", "SRV-SQL", "buh"), "family-guid-victim", "")
	if err != nil {
		t.Fatal(err)
	}

	// На той же координате всплыла ДРУГАЯ родословная.
	result, err := Ingest(ctx, db,
		mssqlCandidate("Чужая", "srv-sql:1433/buh", "SRV-SQL", "buh"), "family-guid-intruder", "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeOverwrite || result.SourceID != victim.SourceID {
		t.Fatalf("итог %+v, ожидалось вытеснение прежнего источника", result)
	}

	// Вытеснен прежний, а не новая база.
	if status := sourceField(t, db, victim.SourceID, "status"); status != "DISPLACED" {
		t.Fatalf("статус вытесненного %s", status)
	}
	// Громкий governance-алерт.
	var class, severity string
	if err := db.QueryRow(
		`SELECT alert_class, severity FROM D_Alerts WHERE alert_type=?`, "OVERWRITE_DETECTED",
	).Scan(&class, &severity); err != nil {
		t.Fatalf("алерт о вытеснении не поднят: %v", err)
	}
	if class != "GOVERNANCE" || severity != "HIGH" {
		t.Fatalf("алерт: класс=%s важность=%s — должен быть громким governance", class, severity)
	}
}

// Файловая база без метки → новая, метка пишется рядом.
func TestIngestNewFileWritesMarker(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	coordinate, _ := NormalizePath(dir)
	candidate := fileCandidate("Бухгалтерия", coordinate, dir)

	result, err := Ingest(context.Background(), db, candidate, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeNew {
		t.Fatalf("итог %+v", result)
	}

	marker, ok, err := ReadMarker(dir)
	if err != nil || !ok {
		t.Fatalf("метка не записана: %v", err)
	}
	if marker.NativeID != result.SourceID {
		t.Fatal("метка несёт чужой native_id")
	}
	if marker.Path != dir {
		t.Fatal("метка не запомнила путь-на-момент")
	}
}

// Стратегии нужен путь, по которому базу открыть, — в исходном регистре, а не
// нормализованная координата. Сканер кладёт его строкой подключения 1С и
// освежает при каждом проходе (design-doc §1.2).
func TestIngestFileKeepsConnectString(t *testing.T) {
	db := openDB(t)
	dir := filepath.Join(t.TempDir(), "DemoTrd")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	coordinate, _ := NormalizePath(dir)

	first, err := Ingest(context.Background(), db, fileCandidate("Демо", coordinate, dir), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := sourceField(t, db, first.SourceID, "connection_1c"); got != onec.FileConnect(dir) {
		t.Fatalf("строка подключения %q", got)
	}
	gotDir, err := onec.FileDir(sourceField(t, db, first.SourceID, "connection_1c"))
	if err != nil || gotDir != dir {
		t.Fatalf("из строки подключения не достать путь: %q %v", gotDir, err)
	}

	// Та же база, путь записан в другом регистре — координата та же,
	// строка подключения освежилась.
	upper := strings.ToUpper(dir[:1]) + dir[1:]
	if upper == dir {
		upper = strings.ToLower(dir[:1]) + dir[1:]
	}
	second, err := Ingest(context.Background(), db, fileCandidate("Демо", coordinate, upper), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if second.SourceID != first.SourceID {
		t.Fatalf("смена регистра пути завела новый источник: %+v", second)
	}
	if got := sourceField(t, db, first.SourceID, "connection_1c"); got != onec.FileConnect(upper) {
		t.Fatalf("строка подключения не освежилась: %q", got)
	}
}

// Метка на месте, путь совпал → штатно, лишнего источника не заводим.
func TestIngestFileWithMatchingMarker(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	coordinate, _ := NormalizePath(dir)
	candidate := fileCandidate("Бухгалтерия", coordinate, dir)

	first, err := Ingest(context.Background(), db, candidate, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Ingest(context.Background(), db, candidate, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if second.Outcome != OutcomeKnown || second.SourceID != first.SourceID {
		t.Fatalf("итог %+v", second)
	}
	if countRows(t, db, `SELECT COUNT(*) FROM R_Sources`) != 1 {
		t.Fatal("повторный скан файловой базы завёл лишний источник")
	}
}

// Метка помнит другое место (базу скопировали или перенесли) → вопрос
// оператору, молча не решаем.
func TestIngestFileMarkerPathMismatch(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	// Оригинал в одном каталоге.
	originalDir := t.TempDir()
	originalCoord, _ := NormalizePath(originalDir)
	original, err := Ingest(ctx, db, fileCandidate("Бухгалтерия", originalCoord, originalDir), "", originalDir)
	if err != nil {
		t.Fatal(err)
	}

	// Метку оригинала копируют в новый каталог вместе с базой — путь в метке
	// указывает на старое место.
	copyDir := t.TempDir()
	if err := WriteMarker(copyDir, Marker{NativeID: original.SourceID, Path: originalDir}); err != nil {
		t.Fatal(err)
	}
	copyCoord, _ := NormalizePath(copyDir)

	result, err := Ingest(ctx, db, fileCandidate("Бухгалтерия", copyCoord, copyDir), "", copyDir)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeNeedsAnswer {
		t.Fatalf("итог %+v, ожидался вопрос оператору", result)
	}
	if countRows(t, db,
		`SELECT COUNT(*) FROM D_LineageRecognitions WHERE operator_decision='PENDING'`) != 1 {
		t.Fatal("вопрос по несовпавшей метке не заведён")
	}
}

// 1С/PG без родословной: принимается как новая без отпечатка (самореферентно).
func TestIngestClientServerWithoutLineage(t *testing.T) {
	db := openDB(t)
	candidate := Candidate{
		Name: "Зарплата", Kind: KindClientServer, Engine: EnginePostgreSQL,
		Coordinate: "pg-srv:5432/zup", CoordinateForm: FormSQL,
		DBServer: "pg-srv", DBName: "zup", DiscoveredBy: ProviderSrvInfo,
	}
	result, err := Ingest(context.Background(), db, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != OutcomeNew {
		t.Fatalf("итог %+v", result)
	}
	// Родословная самореферентна → в колонке NULL, но источник заведён.
	if sourceField(t, db, result.SourceID, "lineage_fingerprint") != "" {
		t.Fatal("у PG-базы появилась внешняя родословная")
	}
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// Перескан знакомой координаты обновляет observed-адрес СУБД: хост реестра
// появляется у уже заведённых источников, иначе «локальный» адрес так и
// остался бы неразрешённым и база не копировалась бы (v1.31).
func TestTouchSourceRefreshesConnectionDB(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	candidate := mssqlCandidate("Бухгалтерия", "localhost:1433/buh", "localhost", "buh")
	first, err := Ingest(ctx, db, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := sourceField(t, db, first.SourceID, "connection_db"); got != `{"server":"localhost","database":"buh"}` {
		t.Fatalf("подключение без хоста реестра: %s", got)
	}

	candidate.RegistryHost = "192.168.78.121"
	again, err := Ingest(ctx, db, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if again.Outcome != OutcomeKnown || again.SourceID != first.SourceID {
		t.Fatalf("итог %+v, ожидалась знакомая координата", again)
	}
	if got := sourceField(t, db, first.SourceID, "connection_db"); got !=
		`{"server":"localhost","database":"buh","registry_host":"192.168.78.121"}` {
		t.Fatalf("хост реестра не записан при перескане: %s", got)
	}
	// Координата — идентичность: перескан её не меняет.
	if got := sourceField(t, db, first.SourceID, "normalized_coordinate"); got != "localhost:1433/buh" {
		t.Fatalf("координата изменилась при перескане: %s", got)
	}
}

// Один каталог — один источник, даже если привязки ещё нет (v1.42).
//
// Копия, ждущая решения оператора, не привязана к координате намеренно. До
// этой правки каждый следующий скан считал её новой и заводил ещё одну запись:
// за пять проходов в списке появлялось пять одинаковых копий.
func TestIngestDoesNotDuplicatePendingCopy(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	candidate := mssqlCandidate("Бухгалтерия", "srv-sql:1433/buh", "SRV-SQL", "buh")
	original, err := Ingest(ctx, db, candidate, "family-guid-1", "")
	if err != nil {
		t.Fatal(err)
	}
	copied := mssqlCandidate("Бухгалтерия (тест)", "test-sql:1433/buh_test", "TEST-SQL", "buh_test")
	first, err := Ingest(ctx, db, copied, "family-guid-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if first.Outcome != OutcomeCopy {
		t.Fatalf("первый проход: %+v", first)
	}

	for i := 0; i < 3; i++ {
		again, err := Ingest(ctx, db, copied, "family-guid-1", "")
		if err != nil {
			t.Fatal(err)
		}
		if again.SourceID != first.SourceID {
			t.Fatalf("проход %d завёл новый источник %s вместо %s", i+2, again.SourceID, first.SourceID)
		}
	}
	if got := countRows(t, db, `SELECT COUNT(*) FROM R_Sources WHERE source_type='CLIENT_SERVER'`); got != 2 {
		t.Fatalf("источников %d, ожидалось 2 (оригинал и одна копия)", got)
	}
	if original.SourceID == first.SourceID {
		t.Fatal("копия получила идентификатор оригинала")
	}
}
