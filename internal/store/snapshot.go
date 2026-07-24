package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Snapshot делает целостную копию состояния в отдельный файл.
//
// `VACUUM INTO` — единственный способ снять согласованный снимок под нагрузкой:
// он читает базу в одной транзакции и пишет чистый компактный файл без WAL и
// «мусорных» страниц. Простое копирование файла при включённом WAL дало бы
// снимок без незакоммиченного хвоста.
type Snapshot struct{ db *sql.DB }

func NewSnapshot(db *sql.DB) *Snapshot { return &Snapshot{db: db} }

// SnapshotInto пишет снимок в path. Файл не должен существовать — VACUUM INTO
// откажется писать поверх, и это правильно: перезапись чужого файла молча
// была бы опаснее отказа.
func (s *Snapshot) SnapshotInto(ctx context.Context, path string) error {
	// Путь идёт в текст SQL: параметром VACUUM INTO его не принимает.
	// Экранируем как строковый литерал, удваивая апостроф.
	quoted := "'" + strings.ReplaceAll(path, "'", "''") + "'"
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO "+quoted); err != nil {
		return fmt.Errorf("снять снимок состояния в %s: %w", path, err)
	}
	return nil
}
