package store

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite" // чистый Go, без cgo: один бинарник под Windows и Linux
)

// Open открывает файл состояния инстанса и приводит схему к текущей версии.
// Прагмы: foreign_keys — модель на них опирается (родословная, ключи точек);
// WAL — фоновая ротация и verify читают, пока задача пишет.
func Open(path string) (*sql.DB, error) {
	dsn := path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("открыть %s: %w", path, err)
	}
	// SQLite — один писатель; пул на несколько соединений даёт SQLITE_BUSY
	// вместо очереди.
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("подключиться к %s: %w", path, err)
	}
	if err := Migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}
