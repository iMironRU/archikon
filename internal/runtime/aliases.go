package runtime

import (
	"context"
	"database/sql"
	"errors"

	"github.com/archikon/archikon/internal/intent"
)

// DBAliases читает алиасы и отдаёт их строкой JSON — так их принимает
// ResolveDB и не надо тащить карту через все вызовы. Нет настройки — пусто.
func DBAliases(ctx context.Context, db *sql.DB) (string, error) {
	var raw sql.NullString
	err := db.QueryRowContext(ctx,
		`SELECT value FROM R_InstanceSettings WHERE key = ?`, intent.SettingDBAliases).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return raw.String, nil
}
