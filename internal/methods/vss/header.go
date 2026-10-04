package vss

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Заголовок файла базы 1С. Формат не документирован; раскладка снята с живых
// баз платформы 8.3 (формат 8.3.8):
//
//	[0:8]   сигнатура «1CDBMSV8»
//	[8:12]  версия формата, по байту: 8.3.8.0
//	[12:16] длина файла в страницах, little-endian
//	[16:20] не используется проверкой
//	[20:24] размер страницы в байтах, little-endian
//
// Длина в страницах, умноженная на размер страницы, совпадает с размером файла
// байт в байт. На этом держится дешёвая структурная проверка: оборванная или
// дописанная мусором копия её не проходит.
const (
	headerSize = 24
	signature  = "1CDBMSV8"
)

// Размеры страницы, которые платформа допускает при создании базы.
var knownPageSizes = map[uint32]bool{4096: true, 8192: true, 16384: true, 32768: true, 65536: true}

var (
	// ErrNotInfobase — файл не похож на базу 1С.
	ErrNotInfobase = errors.New("файл не похож на базу 1С")
	// ErrSizeMismatch — длина из заголовка не сходится с фактической.
	ErrSizeMismatch = errors.New("размер файла базы не сходится с заголовком")
)

// Header — то, что проверка берёт из заголовка.
type Header struct {
	Version  [4]byte
	Pages    uint32
	PageSize uint32
}

// ExpectedSize — сколько байт должен занимать файл с таким заголовком.
func (h Header) ExpectedSize() int64 { return int64(h.Pages) * int64(h.PageSize) }

func (h Header) String() string {
	return fmt.Sprintf("формат %d.%d.%d.%d, страниц %d по %d байт",
		h.Version[0], h.Version[1], h.Version[2], h.Version[3], h.Pages, h.PageSize)
}

// ReadHeader читает и разбирает заголовок.
func ReadHeader(r io.Reader) (Header, error) {
	var raw [headerSize]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return Header{}, fmt.Errorf("%w: файл короче заголовка", ErrNotInfobase)
		}
		return Header{}, fmt.Errorf("прочитать заголовок базы: %w", err)
	}
	if string(raw[:8]) != signature {
		return Header{}, fmt.Errorf("%w: нет сигнатуры %s", ErrNotInfobase, signature)
	}

	var h Header
	copy(h.Version[:], raw[8:12])
	h.Pages = binary.LittleEndian.Uint32(raw[12:16])
	h.PageSize = binary.LittleEndian.Uint32(raw[20:24])

	if h.Version[0] != 8 {
		return Header{}, fmt.Errorf("%w: неизвестная версия формата %v", ErrNotInfobase, h.Version)
	}
	if !knownPageSizes[h.PageSize] {
		return Header{}, fmt.Errorf("%w: неправдоподобный размер страницы %d", ErrNotInfobase, h.PageSize)
	}
	if h.Pages == 0 {
		return Header{}, fmt.Errorf("%w: в заголовке ноль страниц", ErrNotInfobase)
	}
	return h, nil
}

// Служебные страницы формата 8.3.8: за заголовком идут таблица свободных
// страниц (начинается с 1C FF) и корневой объект (1C FD). Сверено с живыми
// базами и с разбором формата в tool1cd. Формат 8.2.14 устроен иначе —
// там проверяются только заголовок и длина.
var (
	sigFreePages = []byte{0x1C, 0xFF}
	sigRootPage  = []byte{0x1C, 0xFD}
)

// hasServicePages — формат, у которого служебные страницы известны.
func (h Header) hasServicePages() bool { return h.Version == [4]byte{8, 3, 8, 0} }

// servicePagesSpan — сколько байт после заголовка нужно прочитать, чтобы
// увидеть начало страниц 1 и 2.
func (h Header) servicePagesSpan() int64 { return 2*int64(h.PageSize) + 2 - headerSize }

// checkServicePages проверяет начало страниц 1 и 2. afterHeader — байты файла
// сразу за заголовком, не короче servicePagesSpan.
func (h Header) checkServicePages(afterHeader []byte) error {
	page1 := int64(h.PageSize) - headerSize
	page2 := 2*int64(h.PageSize) - headerSize
	if h.Pages < 3 || int64(len(afterHeader)) < h.servicePagesSpan() {
		return fmt.Errorf("%w: нет служебных страниц", ErrNotInfobase)
	}
	if !bytes.Equal(afterHeader[page1:page1+2], sigFreePages) {
		return fmt.Errorf("%w: страница 1 — не таблица свободных страниц", ErrNotInfobase)
	}
	if !bytes.Equal(afterHeader[page2:page2+2], sigRootPage) {
		return fmt.Errorf("%w: страница 2 — не корневой объект", ErrNotInfobase)
	}
	return nil
}

// CheckSize сверяет длину файла с заголовком.
func (h Header) CheckSize(actual int64) error {
	if actual != h.ExpectedSize() {
		return fmt.Errorf("%w: по заголовку %d байт, по факту %d", ErrSizeMismatch, h.ExpectedSize(), actual)
	}
	return nil
}
