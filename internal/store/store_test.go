package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestMigrateCreatesSchema(t *testing.T) {
	db := openTestDB(t)

	want := []string{
		"R_Sources", "R_Policies", "R_Destinations", "R_NotificationChannels",
		"R_RecoveryPoints", "D_BackupTasks", "D_Restores", "D_LineageRecognitions",
		"D_LineageMerges", "D_Alerts", "S_IntentJournal", "S_PointKeys",
		"S_CoordinateHistory", "S_CoordinateBindings", "S_Secrets",
	}
	for _, name := range want {
		var got string
		err := db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name,
		).Scan(&got)
		if err != nil {
			t.Fatalf("таблица %s не создана: %v", name, err)
		}
	}

	var view string
	if err := db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='view' AND name='V_Catalog'`,
	).Scan(&view); err != nil {
		t.Fatalf("проекция V_Catalog не создана: %v", err)
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	db := openTestDB(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("повторный прогон миграций: %v", err)
	}
}

// Инв. 22: не более одной активной задачи на источник — семафор в схеме,
// а не только в оркестраторе.
func TestSingleRunningTaskPerSource(t *testing.T) {
	db := openTestDB(t)
	seedSource(t, db, "src-1")

	mustExec(t, db, `INSERT INTO D_BackupTasks(id, source_ref, policy_id, policy_version, status)
	                 VALUES ('task-1','src-1','pol-1',1,'RUNNING')`)

	_, err := db.Exec(`INSERT INTO D_BackupTasks(id, source_ref, policy_id, policy_version, status)
	                   VALUES ('task-2','src-1','pol-1',1,'RUNNING')`)
	if err == nil {
		t.Fatal("вторая активная задача на источник прошла — семафор не работает")
	}

	// Завершённые задачи под ограничение не попадают.
	mustExec(t, db, `UPDATE D_BackupTasks SET status='SUCCESS' WHERE id='task-1'`)
	mustExec(t, db, `INSERT INTO D_BackupTasks(id, source_ref, policy_id, policy_version, status)
	                 VALUES ('task-2','src-1','pol-1',1,'RUNNING')`)
}

// Инв. 5: точка переживает источник — удаление источника не каскадится.
func TestPointSurvivesSourceDeletionAttempt(t *testing.T) {
	db := openTestDB(t)
	seedSource(t, db, "src-1")
	seedDestination(t, db, "dst-1")
	mustExec(t, db, `INSERT INTO D_BackupTasks(id, source_ref, policy_id, policy_version, status)
	                 VALUES ('task-1','src-1','pol-1',1,'SUCCESS')`)
	mustExec(t, db, `INSERT INTO R_RecoveryPoints
	                 (id, source_ref, task_ref, class_type, destination_ref,
	                  artifact_key, artifact_hash, artifact_size)
	                 VALUES ('pt-1','src-1','task-1','PHYSICAL','dst-1',
	                         'sources/src-1/x.bin','deadbeef',1024)`)

	if _, err := db.Exec(`DELETE FROM R_Sources WHERE native_id='src-1'`); err == nil {
		t.Fatal("источник удалился при живой точке — точка осиротела бы молча")
	}
}

// Витрина каталога: restorable только жив + подтверждена + meta.yml дописан.
func TestCatalogRestorableRule(t *testing.T) {
	db := openTestDB(t)
	seedSource(t, db, "src-1")
	seedDestination(t, db, "dst-1")
	mustExec(t, db, `INSERT INTO D_BackupTasks(id, source_ref, policy_id, policy_version, status)
	                 VALUES ('task-1','src-1','pol-1',1,'SUCCESS')`)

	insertPoint := func(id, trust, state string, meta int) {
		t.Helper()
		mustExec(t, db, `INSERT INTO R_RecoveryPoints
			(id, source_ref, task_ref, class_type, destination_ref,
			 artifact_key, artifact_hash, artifact_size, trust_status, artifact_state, meta_yml_written)
			VALUES (?,'src-1','task-1','PHYSICAL','dst-1',?, 'hash', 1, ?, ?, ?)`,
			id, "sources/src-1/"+id+".bin", trust, state, meta)
	}
	insertPoint("pt-ok", "CONFIRMED", "ALIVE", 1)
	insertPoint("pt-unconfirmed", "UNCONFIRMED", "ALIVE", 1)
	insertPoint("pt-expired", "CONFIRMED", "EXPIRED", 1)
	insertPoint("pt-no-meta", "CONFIRMED", "ALIVE", 0)

	rows, err := db.Query(`SELECT id FROM V_Catalog WHERE restorable = 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var got []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		got = append(got, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "pt-ok" {
		t.Fatalf("restorable = %v, ожидалась только pt-ok", got)
	}
}

func seedSource(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO R_Sources
		(native_id, name, source_type, engine, normalized_coordinate, coordinate_form, status)
		VALUES (?, ?, 'CLIENT_SERVER', 'MSSQL', 'srv-sql:1433/buh', 'SQL', 'OK')`, id, "База "+id)
}

func seedDestination(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO R_Destinations
		(id, name, plugin_type, connection_endpoint, capabilities_json)
		VALUES (?, ?, 'local', '{}', '{}')`, id, "Назначение "+id)
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}
