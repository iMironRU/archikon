//go:build windows

package vss

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// infobaseInUse — открыта ли база хоть кем-то. Для резервного копирования это
// не запрет, а факт: снимок тома снимается и с открытой базы.
func infobaseInUse(path string) bool {
	return errors.Is(assertNotInUse(path), ErrInfobaseInUse)
}

// assertNotInUse — не держит ли базу открытой хоть один процесс.
//
// Пробуем открыть файл монопольно (без разделения): если его открыл клиент
// 1С — в любом режиме, — Windows откажет. Отказ переноса файла тоже это
// поймал бы, но только если платформа открывает базу без FILE_SHARE_DELETE;
// монопольное открытие от этой подробности не зависит.
func assertNotInUse(path string) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("путь %s: %w", path, err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return ErrInfobaseInUse
		}
		return fmt.Errorf("проверить, свободна ли база %s: %w", path, err)
	}
	return windows.CloseHandle(handle)
}
