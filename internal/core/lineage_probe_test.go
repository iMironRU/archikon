package core

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/archikon/archikon/internal/store"
	"github.com/archikon/archikon/pkg/sdk"
)

// openCoreDB — пустая база инстанса: миграции накатаны, источник заводим сами.
func openCoreDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// seedSource — минимальный источник, чтобы было куда писать родословную.
func seedSource(t *testing.T, db *sql.DB, id, engine, status string) {
	t.Helper()
	if _, err := db.Exec(
		`INSERT INTO R_Sources (native_id, name, source_type, engine, normalized_coordinate,
		                        coordinate_form, status, data_category)
		 VALUES (?, ?, 'CLIENT_SERVER', ?, ?, 'SQL', ?, 'ACCOUNTING')`,
		id, id, engine, "srv:1433/"+id, status); err != nil {
		t.Fatal(err)
	}
}

// lineageMethod2 — метод, который умеет отдавать родословную (для проверки).
type lineageMethod2 struct {
	fakeMethod
	lineage  string
	readErr  error
	readCall *int
}

func (l *lineageMethod2) Manifest() sdk.MethodManifest {
	m := l.manifest
	m.ProvidesLineage = true
	return m
}

func (l *lineageMethod2) ReadLineage(context.Context, sdk.ConnectionInfo) (string, error) {
	if l.readCall != nil {
		*l.readCall++
	}
	return l.lineage, l.readErr
}

// Родословная дочитывается сразу после удачной проверки — до первой копии.
//
// Окно, в котором SQL-базу нельзя опознать (переставили экземпляр, сменили имя
// сервера), не должно длиться до ночного бэкапа (v1.44).
func TestProbeStoresLineage(t *testing.T) {
	db := openCoreDB(t)
	seedSource(t, db, "src-sql", "MSSQL", "READY")
	reads := 0
	method := &lineageMethod2{lineage: "family-guid-42", readCall: &reads}

	confirmLineageOnProbe(context.Background(), db, method, sdk.ConnectionInfo{}, "src-sql")

	if reads != 1 {
		t.Fatalf("родословную читали %d раз, ожидалось 1", reads)
	}
	var got string
	if err := db.QueryRow(`SELECT COALESCE(lineage_fingerprint,'') FROM R_Sources WHERE native_id='src-sql'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "family-guid-42" {
		t.Fatalf("родословная в базе %q", got)
	}

	// Второй раз не перечитываем: записанная родословная — уже факт.
	confirmLineageOnProbe(context.Background(), db, method, sdk.ConnectionInfo{}, "src-sql")
	if reads != 1 {
		t.Fatalf("родословную перечитали без нужды: %d", reads)
	}
}

// Ошибка чтения не должна ничего портить: проверка источника остаётся зелёной,
// родословная дочитается на первой задаче.
func TestProbeLineageErrorKeepsSource(t *testing.T) {
	db := openCoreDB(t)
	seedSource(t, db, "src-err", "MSSQL", "READY")
	method := &lineageMethod2{readErr: context.DeadlineExceeded}

	confirmLineageOnProbe(context.Background(), db, method, sdk.ConnectionInfo{}, "src-err")

	var got *string
	if err := db.QueryRow(`SELECT lineage_fingerprint FROM R_Sources WHERE native_id='src-err'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("при ошибке записали родословную %q", *got)
	}
}
