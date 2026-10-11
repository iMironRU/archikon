package mssql

import (
	"errors"
	"fmt"
	"strings"

	mssqldrv "github.com/microsoft/go-mssqldb"
)

// Ошибки SQL Server, которые говорят о вызове, а не о копии.
//
// RESTORE VERIFYONLY отвечает «копия битая» и «проверить не могу» одинаково —
// исключением. Но приговор копии (инв. 21) выносится только по первому:
// нет прав, файл не виден серверу, нет связи — это повод для ошибки вызова, а
// не для громкого «точка перестала быть восстановимой». Иначе неверно
// настроенный staging выглядел бы как порча всех копий разом.
var callErrorNumbers = map[int32]string{
	229:   "нет прав на объект",
	230:   "нет прав на столбец",
	262:   "нет права (для проверки копии нужно CREATE DATABASE)",
	297:   "нет прав у учётной записи",
	300:   "нет права VIEW SERVER STATE",
	916:   "учётная запись не может открыть базу",
	3201:  "SQL Server не может открыть файл копии (staging не виден серверу или нет прав)",
	4060:  "не открыть базу",
	15247: "нет прав на действие",
	18456: "не удалось войти",
}

// isCallError — ошибка вызова (сеть, права, видимость файла), а не порча копии.
func isCallError(err error) (bool, string) {
	var sqlErr mssqldrv.Error
	if !errors.As(err, &sqlErr) {
		// Не ответ сервера — значит, до проверки копии дело не дошло.
		return true, "SQL Server не ответил"
	}
	all := sqlErr.All
	if len(all) == 0 {
		all = []mssqldrv.Error{sqlErr}
	}
	for _, e := range all {
		if reason, ok := callErrorNumbers[e.Number]; ok {
			return true, reason
		}
	}
	return false, ""
}

// serverError — ошибка SQL Server со всеми сообщениями ответа.
//
// RESTORE и BACKUP отвечают пачкой: причина («нет монопольного доступа»,
// «нет места») идёт первой, а последним — общее «... is terminating
// abnormally». Драйвер в Error() отдаёт только последнее, и оператор видел
// бы итог без причины.
type serverError struct {
	msg string
	err error
}

func (e serverError) Error() string { return e.msg }
func (e serverError) Unwrap() error { return e.err }

// withServerDetails дополняет ошибку всеми сообщениями сервера. Не ответ
// сервера и одиночное сообщение возвращаются как есть.
func withServerDetails(err error) error {
	var sqlErr mssqldrv.Error
	if !errors.As(err, &sqlErr) || len(sqlErr.All) < 2 {
		return err
	}
	msgs := make([]string, 0, len(sqlErr.All))
	for _, e := range sqlErr.All {
		msgs = append(msgs, fmt.Sprintf("%s (%d)", strings.TrimSpace(e.Message), e.Number))
	}
	return serverError{msg: "mssql: " + strings.Join(msgs, "; "), err: err}
}
