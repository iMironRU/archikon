//go:build !windows

package scan

// driveToUNC — вне Windows букв дисков нет: локальный путь и UNC не сводятся.
func driveToUNC(string) (string, bool) { return "", false }

// uncToDrive — обратное соответствие тоже только у Windows.
func uncToDrive(string) (string, bool) { return "", false }

// longPathAlias — вне Windows коротких имён 8.3 нет.
func longPathAlias(string) (string, bool) { return "", false }
