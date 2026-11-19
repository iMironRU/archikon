//go:build windows

package scan

import (
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// mpr — библиотека сетевых подключений Windows: в ней WNetGetConnection,
// которой реестр не заменяет: буква диска может быть подключена пользователем
// без записи в постоянные подключения.
var mpr = windows.NewLazySystemDLL("mpr.dll")

// driveToUNC — `d:/bases` → `//server/share/bases`, если D: — сетевой диск.
// Локальный диск возвращает false: у него нет UNC-формы, и придумывать её нельзя.
func driveToUNC(p string) (string, bool) {
	drive, rest := splitDrive(p)
	if drive == "" {
		return "", false
	}
	remote, ok := netConnection(drive + "/")
	if !ok {
		return "", false
	}
	remote = strings.TrimRight(strings.ReplaceAll(strings.ToLower(remote), "\\", "/"), "/")
	if !strings.HasPrefix(remote, "//") {
		return "", false
	}
	return remote + rest, true
}

// uncToDrive — обратное соответствие: перечисляем подключённые диски и ищем
// тот, что смотрит в эту шару. Нужно, когда базу раньше видели по UNC.
func uncToDrive(p string) (string, bool) {
	for c := 'a'; c <= 'z'; c++ {
		drive := string(c) + ":"
		remote, ok := netConnection(drive + "/")
		if !ok {
			continue
		}
		remote = strings.TrimRight(strings.ReplaceAll(strings.ToLower(remote), "\\", "/"), "/")
		if remote == "" || !strings.HasPrefix(p, remote) {
			continue
		}
		if candidate := strings.ToLower(drive) + strings.TrimPrefix(p, remote); candidate != p {
			return candidate, true
		}
	}
	return "", false
}

// longPathAlias — `c:/progra~1/...` → `c:/program files/...`.
//
// Короткие имена даёт сам Windows, когда путь длиннее предела; 1С может записать
// базу и так, и так. Разворачиваем только существующий путь: для несуществующего
// честно отвечаем «нет формы».
func longPathAlias(p string) (string, bool) {
	native := strings.ReplaceAll(p, "/", "\\")
	name, err := syscall.UTF16PtrFromString(native)
	if err != nil {
		return "", false
	}
	buf := make([]uint16, 4096)
	n, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetLongPathNameW").Call(
		uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if n == 0 || n >= uintptr(len(buf)) {
		return "", false
	}
	long := syscall.UTF16ToString(buf[:n])
	long = strings.ToLower(strings.ReplaceAll(long, "\\", "/"))
	if long == p {
		return "", false
	}
	return long, true
}

// netConnection — удалённый путь сетевого диска через WNetGetConnection.
func netConnection(localName string) (string, bool) {
	proc := mpr.NewProc("WNetGetConnectionW")
	name, err := syscall.UTF16FromString(localName)
	if err != nil {
		return "", false
	}
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	r, _, _ := proc.Call(
		uintptr(unsafe.Pointer(&name[0])),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if r != 0 { // ERROR_SUCCESS == 0
		return "", false
	}
	return syscall.UTF16ToString(buf[:size]), true
}
