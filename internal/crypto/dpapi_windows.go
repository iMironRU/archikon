//go:build windows

package crypto

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// DPAPI (CryptProtectData) — шифрование «для этой машины»: ключ выводит сама
// Windows из учётной записи/машины, наружу он не выходит.
//
// Зачем продукту: служба после перезапуска встаёт в LOCKED, а в LOCKED
// планировщик не работает — то есть копии не делаются молча, пока оператор не
// откроет панель и не введёт фразу. Для сервера резервного копирования это
// недопустимо: ребут ночью означает ночь без копий. Оператор может разрешить
// авторазблокировку, и тогда фраза лежит на диске запечатанной DPAPI.
//
// Граница честная: любой, у кого есть права администратора и доступ к диску,
// фразу достанет. Поэтому это выбор оператора, а не поведение по умолчанию.

var (
	crypt32               = syscall.NewLazyDLL("crypt32.dll")
	kernel32              = syscall.NewLazyDLL("kernel32.dll")
	procCryptProtectData  = crypt32.NewProc("CryptProtectData")
	procCryptUnprotect    = crypt32.NewProc("CryptUnprotectData")
	procLocalFree         = kernel32.NewProc("LocalFree")
	crpProtectUIForbidden = 0x1 // CRYPTPROTECT_UI_FORBIDDEN
)

type dataBlob struct {
	size uint32
	data *byte
}

// ErrDPAPINotAvailable — платформа без DPAPI (не Windows).
var ErrDPAPINotAvailable = errors.New("DPAPI доступен только в Windows")

// SealForMachine шифрует данные ключом машины.
func SealForMachine(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("нечего запечатывать: пустые данные")
	}
	in := dataBlob{size: uint32(len(plain)), data: &plain[0]}
	var out dataBlob
	// LocalMachine: ключ привязан к машине, а не к учётной записи службы —
	// иначе смена учётки службы делала бы файл бесполезным.
	ret, _, err := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(&in)), 0, 0, 0, 0,
		uintptr(crpProtectUIForbidden|0x4), // + CRYPTPROTECT_LOCAL_MACHINE
		uintptr(unsafe.Pointer(&out)))
	if ret == 0 {
		return nil, fmt.Errorf("запечатать DPAPI: %w", err)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.data)))
	return blobBytes(out), nil
}

// OpenForMachine расшифровывает то, что запечатал SealForMachine на этой машине.
func OpenForMachine(sealed []byte) ([]byte, error) {
	if len(sealed) == 0 {
		return nil, errors.New("пустой запечатанный файл")
	}
	in := dataBlob{size: uint32(len(sealed)), data: &sealed[0]}
	var out dataBlob
	ret, _, err := procCryptUnprotect.Call(
		uintptr(unsafe.Pointer(&in)), 0, 0, 0, 0,
		uintptr(crpProtectUIForbidden),
		uintptr(unsafe.Pointer(&out)))
	if ret == 0 {
		return nil, fmt.Errorf("распечатать DPAPI: %w", err)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.data)))
	return blobBytes(out), nil
}

func blobBytes(b dataBlob) []byte {
	out := make([]byte, b.size)
	copy(out, unsafe.Slice(b.data, b.size))
	return out
}
