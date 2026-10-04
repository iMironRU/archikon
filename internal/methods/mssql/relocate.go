package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// backupFile — файл базы, записанный в копии (RESTORE FILELISTONLY).
type backupFile struct {
	LogicalName string
	Type        string // D — данные, L — журнал, F/S — полнотекст/filestream
}

// planRelocations раскладывает файлы восстанавливаемой базы.
//
// Без MOVE SQL Server кладёт файлы туда, где они были у оригинала, — и при
// восстановлении рядом с живым оригиналом упирается в его же открытые .mdf.
// Поэтому:
//   - цель уже есть (откат или затирание) — каждый логический файл ложится
//     на место одноимённого файла цели: база занимает свои же файлы;
//   - цели нет — новые файлы в каталогах данных и журналов экземпляра по
//     умолчанию, с именем цели в начале, чтобы не столкнуться с оригиналом.
//
// Явные перемещения из конфигурации (Relocations) главнее — их задал оператор.
func planRelocations(files []backupFile, targetFiles map[string]string, dataDir, logDir, target string) []FileRelocation {
	moves := make([]FileRelocation, 0, len(files))
	dataSeen := 0
	for _, f := range files {
		if existing, ok := targetFiles[strings.ToLower(f.LogicalName)]; ok {
			moves = append(moves, FileRelocation{LogicalName: f.LogicalName, TargetPath: existing})
			continue
		}
		dir, ext := dataDir, ".ndf"
		switch strings.ToUpper(f.Type) {
		case "L":
			dir, ext = logDir, ".ldf"
		case "D":
			if dataSeen == 0 {
				ext = ".mdf"
			}
			dataSeen++
		}
		name := fileSafe(target) + "_" + fileSafe(f.LogicalName) + ext
		moves = append(moves, FileRelocation{LogicalName: f.LogicalName, TargetPath: joinSQLPath(dir, name)})
	}
	return moves
}

// fileSafe оставляет в имени файла только то, что пройдёт на любой ФС.
func fileSafe(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		case r > 127:
			return r // кириллица в имени файла SQL Server не мешает
		default:
			return '_'
		}
	}, s)
}

// readRelocationFacts собирает с сервера всё, что нужно planRelocations.
func readRelocationFacts(ctx context.Context, db *sql.DB, sqlSidePath, target string) (
	files []backupFile, targetFiles map[string]string, dataDir, logDir string, err error,
) {
	stmt, err := buildFileListStatement(sqlSidePath)
	if err != nil {
		return nil, nil, "", "", err
	}
	if files, err = readFileList(ctx, db, stmt); err != nil {
		return nil, nil, "", "", err
	}

	targetFiles = map[string]string{}
	rows, err := db.QueryContext(ctx,
		`SELECT name, physical_name FROM sys.master_files WHERE database_id = DB_ID(@p1)`, target)
	if err != nil {
		return nil, nil, "", "", fmt.Errorf("прочитать файлы базы %s: %w", target, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, physical string
		if err := rows.Scan(&name, &physical); err != nil {
			return nil, nil, "", "", fmt.Errorf("прочитать файлы базы %s: %w", target, err)
		}
		targetFiles[strings.ToLower(name)] = physical
	}
	if err := rows.Err(); err != nil {
		return nil, nil, "", "", fmt.Errorf("прочитать файлы базы %s: %w", target, err)
	}

	var data, log sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT CAST(SERVERPROPERTY('InstanceDefaultDataPath') AS nvarchar(4000)),
		        CAST(SERVERPROPERTY('InstanceDefaultLogPath') AS nvarchar(4000))`).Scan(&data, &log); err != nil {
		return nil, nil, "", "", fmt.Errorf("узнать каталоги данных экземпляра: %w", err)
	}
	if data.String == "" || log.String == "" {
		return nil, nil, "", "", fmt.Errorf(
			"экземпляр не сообщает каталоги данных: задайте relocations для восстановления вручную")
	}
	return files, targetFiles, data.String, log.String, nil
}

// readFileList читает RESTORE FILELISTONLY. Набор колонок меняется от версии к
// версии SQL Server, поэтому берём нужные по имени, а не по позиции.
func readFileList(ctx context.Context, db *sql.DB, stmt string) ([]backupFile, error) {
	rows, err := db.QueryContext(ctx, stmt)
	if err != nil {
		return nil, fmt.Errorf("прочитать состав копии: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("прочитать состав копии: %w", err)
	}
	logical, kind := -1, -1
	for i, c := range cols {
		switch strings.ToLower(c) {
		case "logicalname":
			logical = i
		case "type":
			kind = i
		}
	}
	if logical < 0 || kind < 0 {
		return nil, fmt.Errorf("в ответе FILELISTONLY нет LogicalName/Type: %v", cols)
	}

	var files []backupFile
	for rows.Next() {
		values := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("прочитать состав копии: %w", err)
		}
		files = append(files, backupFile{LogicalName: values[logical].String, Type: values[kind].String})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("прочитать состав копии: %w", err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("копия не перечисляет ни одного файла базы")
	}
	return files, nil
}
