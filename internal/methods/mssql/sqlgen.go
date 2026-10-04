package mssql

import (
	"fmt"
	"strings"
)

// Идентификаторы и пути в BACKUP/RESTORE нельзя передать параметрами: T-SQL
// не принимает их в этих позициях. Значит, они попадают в текст запроса — и
// экранирование здесь единственная защита. Имя базы приходит от 1С, то есть
// снаружи; путь строит ядро, но проверять дешевле, чем доверять.
//
// Собираем текст отдельными чистыми функциями — их можно проверить тестами,
// не поднимая SQL Server.

// quoteIdent оборачивает идентификатор в скобки, удваивая закрывающую.
func quoteIdent(name string) string {
	return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
}

// quoteLiteral оборачивает строку в юникодный литерал, удваивая апостроф.
func quoteLiteral(s string) string {
	return "N'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// ErrUnsafeValue — значение, которому нет места в тексте запроса.
type ErrUnsafeValue struct {
	Kind  string
	Value string
}

func (e *ErrUnsafeValue) Error() string {
	return fmt.Sprintf("%s содержит недопустимые символы: %q", e.Kind, e.Value)
}

// checkSafe отсекает то, что не должно доезжать до текста запроса ни при каком
// экранировании: перевод строки прячет продолжение команды от глаз в логе,
// нулевой байт обрубает строку на стороне драйвера.
func checkSafe(kind, value string) error {
	if value == "" {
		return &ErrUnsafeValue{Kind: kind, Value: value}
	}
	if strings.ContainsAny(value, "\x00\r\n") {
		return &ErrUnsafeValue{Kind: kind, Value: value}
	}
	return nil
}

// buildBackupStatement — полная копия базы в файл на стороне SQL Server.
//
// COPY_ONLY обязателен: у администратора может быть своя цепочка полных и
// логовых копий, и обычный BACKUP сбросил бы differential base, поломав её.
// Мы снимаем самодостаточную копию (инв. 3) и не имеем права вмешиваться в
// чужой график.
//
// CHECKSUM считает контрольные суммы страниц при чтении — порча ловится сразу,
// а не через неделю на verify.
func buildBackupStatement(database, path string, compression bool) (string, error) {
	if err := checkSafe("имя базы", database); err != nil {
		return "", err
	}
	if err := checkSafe("путь к файлу копии", path); err != nil {
		return "", err
	}

	options := []string{"COPY_ONLY", "CHECKSUM", "INIT", "FORMAT", "STATS = 10"}
	if compression {
		options = append(options, "COMPRESSION")
	}

	return fmt.Sprintf("BACKUP DATABASE %s TO DISK = %s WITH %s",
		quoteIdent(database), quoteLiteral(path), strings.Join(options, ", ")), nil
}

// buildVerifyStatement — deep-проверка средствами самого SQL Server.
// Читает весь файл и сверяет контрольные суммы; файл должен быть виден
// SQL Server'у, поэтому манифест объявляет VerifyRequiresFile.
func buildVerifyStatement(path string) (string, error) {
	if err := checkSafe("путь к файлу копии", path); err != nil {
		return "", err
	}
	return fmt.Sprintf("RESTORE VERIFYONLY FROM DISK = %s WITH CHECKSUM", quoteLiteral(path)), nil
}

// buildFileListStatement — какие файлы записаны в копии: без этого не
// разложить их при восстановлении рядом с оригиналом.
func buildFileListStatement(path string) (string, error) {
	if err := checkSafe("путь к файлу копии", path); err != nil {
		return "", err
	}
	return fmt.Sprintf("RESTORE FILELISTONLY FROM DISK = %s", quoteLiteral(path)), nil
}

// FileRelocation — куда положить файл базы при восстановлении на новое место.
type FileRelocation struct {
	LogicalName string `json:"logical_name"`
	TargetPath  string `json:"target_path"`
}

// buildRestoreStatement — одношаговое восстановление (цепочек нет, инв. 3),
// поэтому ни NORECOVERY, ни последующих шагов.
//
// REPLACE ставится только при destructive-режиме: без него SQL Server сам
// откажется затирать базу другой родословной — и это ровно та защита, которую
// ядро выражает флагом режима замещения.
func buildRestoreStatement(database, path string, destructive bool, moves []FileRelocation) (string, error) {
	if err := checkSafe("имя базы", database); err != nil {
		return "", err
	}
	if err := checkSafe("путь к файлу копии", path); err != nil {
		return "", err
	}

	var options []string
	for _, m := range moves {
		if err := checkSafe("логическое имя файла", m.LogicalName); err != nil {
			return "", err
		}
		if err := checkSafe("путь размещения файла", m.TargetPath); err != nil {
			return "", err
		}
		options = append(options, fmt.Sprintf("MOVE %s TO %s",
			quoteLiteral(m.LogicalName), quoteLiteral(m.TargetPath)))
	}
	if destructive {
		options = append(options, "REPLACE")
	}
	options = append(options, "RECOVERY", "STATS = 10")

	return fmt.Sprintf("RESTORE DATABASE %s FROM DISK = %s WITH %s",
		quoteIdent(database), quoteLiteral(path), strings.Join(options, ", ")), nil
}
