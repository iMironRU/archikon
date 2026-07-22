// Package store — физическая схема и доступ к ней (SQLite).
package store

import (
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Migrate прогоняет ещё не применённые миграции по возрастанию имени файла.
// Каждая миграция выполняется в своей транзакции: применилась целиком либо никак.
func Migrate(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS S_SchemaMigrations (
		name       TEXT PRIMARY KEY,
		applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		return fmt.Errorf("создать таблицу миграций: %w", err)
	}

	names, err := migrationNames()
	if err != nil {
		return err
	}

	for _, name := range names {
		var applied int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM S_SchemaMigrations WHERE name = ?`, name,
		).Scan(&applied); err != nil {
			return fmt.Errorf("проверить миграцию %s: %w", name, err)
		}
		if applied > 0 {
			continue
		}
		if err := applyMigration(db, name); err != nil {
			return err
		}
	}
	return nil
}

func migrationNames() ([]string, error) {
	entries, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return nil, fmt.Errorf("прочитать миграции: %w", err)
	}
	sort.Strings(entries)
	return entries, nil
}

func applyMigration(db *sql.DB, name string) error {
	body, err := migrationFS.ReadFile(name)
	if err != nil {
		return fmt.Errorf("прочитать %s: %w", name, err)
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("начать транзакцию для %s: %w", name, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(string(body)); err != nil {
		return fmt.Errorf("применить %s: %w", name, err)
	}
	if _, err := tx.Exec(
		`INSERT INTO S_SchemaMigrations(name) VALUES (?)`, name,
	); err != nil {
		return fmt.Errorf("отметить %s: %w", name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("зафиксировать %s: %w", name, err)
	}
	return nil
}

// SchemaSQL возвращает текст миграций — для генерации схемы и тестов.
func SchemaSQL() (string, error) {
	names, err := migrationNames()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, name := range names {
		body, err := migrationFS.ReadFile(name)
		if err != nil {
			return "", fmt.Errorf("прочитать %s: %w", name, err)
		}
		b.Write(body)
		b.WriteString("\n")
	}
	return b.String(), nil
}
