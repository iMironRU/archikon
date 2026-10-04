package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ErrStagingRequired — staging не задан, а сам он не выводится: SQL Server на
// другой машине, и куда он пишет копию так, чтобы Архикон её увидел, знает
// только оператор (обычно — шара на хосте SQL Server).
var ErrStagingRequired = errors.New(
	"не задан staging: SQL Server на другой машине — укажите, куда он пишет копию " +
		"(sql_server_path) и как этот каталог видит Архикон (local_path, обычно UNC-шара)")

// resolveStaging — где BACKUP DATABASE оставит файл и где Архикон его заберёт.
//
// Задан оператором — берём как есть. Не задан, а SQL Server на этой же машине —
// каталог бэкапов самого экземпляра (InstanceDefaultBackupPath, SQL 2019+):
// туда служба SQL заведомо может писать, а Архикон, работающий службой
// LocalSystem, — читать. Путь с обеих сторон один и тот же.
//
// «На этой же машине» решает сам SQL Server (MachineName), а не адрес из 1С:
// `.`, IP и сетевое имя одного хоста выглядят по-разному.
func resolveStaging(ctx context.Context, db *sql.DB, cfg Config) (Staging, error) {
	if cfg.Staging.SQLServerPath != "" && cfg.Staging.LocalPath != "" {
		return cfg.Staging, nil
	}
	if cfg.Staging.SQLServerPath != "" || cfg.Staging.LocalPath != "" {
		return Staging{}, errors.New("staging задан наполовину: нужны оба пути — sql_server_path и local_path")
	}

	var machine, backupDir sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT CAST(SERVERPROPERTY('MachineName') AS nvarchar(256)),
		        CAST(SERVERPROPERTY('InstanceDefaultBackupPath') AS nvarchar(4000))`,
	).Scan(&machine, &backupDir); err != nil {
		return Staging{}, fmt.Errorf("узнать каталог бэкапов экземпляра: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return Staging{}, fmt.Errorf("узнать имя этой машины: %w", err)
	}
	if !strings.EqualFold(machine.String, host) {
		return Staging{}, fmt.Errorf("%w (SQL Server на %s, Архикон на %s)", ErrStagingRequired, machine.String, host)
	}
	if backupDir.String == "" {
		// SQL Server старше 2019 этого свойства не знает.
		return Staging{}, fmt.Errorf("%w (экземпляр не сообщает каталог бэкапов по умолчанию)", ErrStagingRequired)
	}
	dir := strings.TrimRight(backupDir.String, `\`)
	return Staging{SQLServerPath: dir, LocalPath: dir}, nil
}

// checkStagingVisible — Архикон обязан видеть staging: иначе копия ляжет на
// стороне SQL Server и там и останется, а задача упадёт после долгого BACKUP.
func checkStagingVisible(st Staging) error {
	info, err := os.Stat(st.LocalPath)
	if err != nil {
		return fmt.Errorf("Архикон не видит staging %s: %w", st.LocalPath, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("staging %s — не каталог", st.LocalPath)
	}
	return nil
}
