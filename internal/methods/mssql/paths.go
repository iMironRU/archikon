package mssql

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// dsn собирает строку подключения. Пароль уходит в неё значением url.Userinfo —
// в текст ошибок и логов драйвера он не попадает.
func dsn(cfg Config, creds Credentials) string {
	query := url.Values{}
	query.Set("database", cfg.Database)
	// Без явного таймаута зависшая СУБД держит задачу бесконечно, и семафор
	// источника (инв. 22) не отпускает следующую.
	query.Set("connection timeout", "30")
	query.Set("encrypt", "true")
	query.Set("trustservercertificate", "true")

	u := url.URL{Scheme: "sqlserver", Host: cfg.Server, RawQuery: query.Encode()}
	if cfg.Port > 0 {
		u.Host = fmt.Sprintf("%s:%d", cfg.Server, cfg.Port)
	}
	if creds.User != "" {
		u.User = url.UserPassword(creds.User, creds.Password)
	}
	return u.String()
}

// stagingFileName — имя временного файла на стороне SQL Server.
// К именованию артефактов отношения не имеет: этот файл живёт минуты и до
// назначения не доезжает под своим именем.
func stagingFileName(database string, at time.Time) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, database)
	return fmt.Sprintf("archikon_%s_%s.bak", safe, at.UTC().Format("20060102T150405Z"))
}

// joinSQLPath склеивает путь так, как его понимает SQL Server: он почти всегда
// на Windows, даже когда Архикон — нет.
func joinSQLPath(dir, name string) string {
	if strings.Contains(dir, "\\") || (len(dir) > 1 && dir[1] == ':') {
		return strings.TrimRight(dir, "\\") + "\\" + name
	}
	return strings.TrimRight(dir, "/") + "/" + name
}

// sqlSideOf переводит локальный путь Архикона в путь, каким тот же файл видит
// SQL Server. Если файл лежит вне staging-каталога, отдаём как есть: сервер
// либо увидит его сам (общий хост), либо честно откажет — молча подставлять
// чужой путь хуже.
func sqlSideOf(st Staging, localPath string) string {
	if st.LocalPath == "" || st.SQLServerPath == "" {
		return localPath
	}
	rel, err := filepath.Rel(st.LocalPath, localPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return localPath
	}
	return joinSQLPath(st.SQLServerPath, filepath.ToSlash(rel))
}
