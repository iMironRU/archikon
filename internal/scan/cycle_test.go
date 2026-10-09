package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// staticProvider отдаёт заранее заданных кандидатов — для проверки цикла без ФС.
type staticProvider struct {
	name       string
	candidates []Candidate
	err        error
}

func (p staticProvider) Name() string { return p.name }
func (p staticProvider) Discover(context.Context) ([]Candidate, error) {
	return p.candidates, p.err
}

// Цикл заводит найденные базы и распознаёт их природу.
func TestCycleDiscoversAndIngests(t *testing.T) {
	db := openDB(t)

	provider := staticProvider{name: "тест", candidates: []Candidate{
		mssqlCandidate("Бухгалтерия", "srv:1433/buh", "srv", "buh"),
		mssqlCandidate("Зарплата", "srv:1433/zup", "srv", "zup"),
	}}

	report, err := Cycle(context.Background(), db, provider)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Outcomes) != 2 {
		t.Fatalf("распознано %d кандидатов: %+v", len(report.Outcomes), report.Outcomes)
	}
	for _, o := range report.Outcomes {
		if o.Outcome != OutcomeNew {
			t.Fatalf("ожидалась новая база, получено %s", o.Outcome)
		}
	}
	if countRows(t, db, `SELECT COUNT(*) FROM R_Sources`) != 2 {
		t.Fatal("источники не заведены")
	}

	// Повторный проход не плодит источники: те же координаты знакомы.
	report, err = Cycle(context.Background(), db, provider)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range report.Outcomes {
		if o.Outcome != OutcomeKnown {
			t.Fatalf("повторный проход: ожидалось KNOWN, получено %s", o.Outcome)
		}
	}
	if countRows(t, db, `SELECT COUNT(*) FROM R_Sources`) != 2 {
		t.Fatal("повторный проход завёл лишние источники")
	}
}

// Сбой поставщика не отменяет остальных и не теряется.
func TestCycleKeepsProviderFailure(t *testing.T) {
	db := openDB(t)

	report, err := Cycle(context.Background(), db,
		staticProvider{name: "битый", err: ErrRegistryUnparsed},
		staticProvider{name: "живой", candidates: []Candidate{
			mssqlCandidate("Бухгалтерия", "srv:1433/buh", "srv", "buh"),
		}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Outcomes) != 1 {
		t.Fatalf("живой поставщик потерян: %+v", report.Outcomes)
	}
	if report.Failures["битый"] == nil {
		t.Fatal("сбой поставщика не попал в отчёт")
	}
}

// Пропажу помечаем только для типов, что реально сканировались: частичный скан
// не должен гасить базы, которых никто не искал.
func TestMarkMissingRespectsScannedKinds(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	// Завели две базы: файловую и клиент-серверную, обе OK.
	fileDir := t.TempDir()
	fileCoord, _ := NormalizePath(fileDir)
	if _, err := Ingest(ctx, db, fileCandidate("Файловая", fileCoord, fileDir), "", fileDir); err != nil {
		t.Fatal(err)
	}
	cs, err := Ingest(ctx, db, mssqlCandidate("Серверная", "srv:1433/buh", "srv", "buh"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE R_Sources SET status='OK'`)

	// Прогнали ТОЛЬКО файловый скан, файловую базу удалили с диска.
	os.RemoveAll(fileDir)
	report, err := Cycle(ctx, db) // без поставщиков — никого не нашли
	if err != nil {
		t.Fatal(err)
	}

	missing, err := MarkMissing(ctx, db, report, map[string]bool{KindFile: true}, []string{filepath.Dir(fileDir)})
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 {
		t.Fatalf("пропавших %d, ожидалась 1 файловая: %v", len(missing), missing)
	}

	// Клиент-серверная НЕ помечена: её тип не сканировался.
	if sourceField(t, db, cs.SourceID, "status") != "OK" {
		t.Fatal("клиент-серверную погасили частичным файловым сканом")
	}
}

// Реальный обход каталога с настоящим файлом базы (заголовок не читаем — только
// наличие *.1CD), сквозь Cycle до записи источника и метки.
func TestCycleWithFileWalkProvider(t *testing.T) {
	db := openDB(t)
	root := t.TempDir()
	baseDir := filepath.Join(root, "Бухгалтерия")
	if err := os.MkdirAll(baseDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "1Cv8.1CD"), []byte("не настоящая база"), 0o640); err != nil {
		t.Fatal(err)
	}

	report, err := Cycle(context.Background(), db, &FileWalkProvider{Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Outcomes) != 1 || report.Outcomes[0].Outcome != OutcomeNew {
		t.Fatalf("итог: %+v", report.Outcomes)
	}

	// Метка легла рядом с базой — повторный скан узнает её.
	if _, ok, _ := ReadMarker(baseDir); !ok {
		t.Fatal("метка не записана рядом с файловой базой")
	}
}

// Каталог убрали из поиска — его базы не «пропали», там просто перестали
// искать (v1.24): файловая база вне обходимых каталогов не помечается.
func TestMarkMissingOnlyUnderScannedRoots(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	inside, outside := t.TempDir(), t.TempDir()
	var ids []string
	for _, dir := range []string{inside, outside} {
		coord, _ := NormalizePath(dir)
		res, err := Ingest(ctx, db, fileCandidate("База "+dir, coord, dir), "", dir)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.SourceID)
	}
	mustExec(t, db, `UPDATE R_Sources SET status='OK'`)

	report, err := Cycle(ctx, db) // никого не нашли
	if err != nil {
		t.Fatal(err)
	}
	missing, err := MarkMissing(ctx, db, report, map[string]bool{KindFile: true}, []string{inside})
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 || missing[0] != ids[0] {
		t.Fatalf("пропавшие %v, ожидалась только база под обходимым каталогом %s", missing, ids[0])
	}
	if sourceField(t, db, ids[1], "status") != "OK" {
		t.Fatal("база вне обходимых каталогов помечена пропавшей")
	}
}
