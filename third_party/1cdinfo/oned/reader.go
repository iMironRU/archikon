// Package oned — чтение файловой базы 1С (1Cv8.1CD) без платформы 1С.
//
// Задача узкая: понять, ЧТО за база — имя и версия конфигурации, локаль, признак
// незавершённого обновления. Полный разбор базы не нужен и не делается: только
// чтение, только нужные блоки, никогда запись.
//
// ОГРАНИЧЕНИЕ ЛИЦЕНЗИИ И ПРОИСХОЖДЕНИЕ. Алгоритм этого пакета — порт логики
// info1cd (github.com/valentingushchin/info1cd, LGPL-3.0, © Valentin Gushchin),
// поэтому пакет распространяется под LGPL-3.0 и живёт отдельным исполняемым
// файлом (archikon-1cdinfo): Архикон запускает его как подпроцесс и читает JSON.
// Так граница между LGPL-компонентом и продуктом остаётся чистой, а падение
// парсера не может уронить службу бэкапа.
//
// Сверка формата дополнительно велась по tool1cd (github.com/e8tools/tool1cd,
// GPL-3.0) — как по независимой реализации того же контейнера.
package oned

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// Ошибки чтения базы.
var (
	ErrNotInfobase = errors.New("файл не является базой 1С (нет сигнатуры 1CDBMSV8)")
	ErrUnsupported = errors.New("формат базы не поддерживается")
	ErrStructure   = errors.New("структура базы не разобрана")
)

// Info — то, что нужно знать о базе.
type Info struct {
	FormatVersion string `json:"format_version"`
	BlockSize     int    `json:"block_size"`
	Locale        string `json:"locale,omitempty"`
	TableCount    int    `json:"table_count,omitempty"`
	ConfigName    string `json:"config_name,omitempty"`
	ConfigVersion string `json:"config_version,omitempty"`
	Modified      bool   `json:"modified"`
	// UpdateIncomplete — «обновление конфигурации не завершено»: в таблице
	// CONFIGSAVE осталась запись (1С не убрала промежуточный файл). Значение
	// берётся из формата так же, как это делает info1cd
	// (testUpdateNotCompleted_8_3_8); из JSON пропадает, когда false.
	UpdateIncomplete bool `json:"update_incomplete,omitempty"`
	// Err — мягкая причина: база прочиталась, но конфигурацию достать не вышло
	// (например, база ещё ни разу не открывалась платформой).
	Err string `json:"error,omitempty"`
}

// reader — файл базы и его геометрия.
type reader struct {
	f       *os.File
	size    int64
	blockSz int
	blocks  int
	format  string
}

const signature = "1CDBMSV8"

// maxBlob — потолок одного блоба: описания конфигурации измеряются килобайтами,
// а неисправная длина в записи не должна превращаться в чтение гигабайтов.
const maxBlob = 8 << 20

// open открывает базу и читает заголовок.
func open(path string) (*reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	head := make([]byte, 40)
	if _, err := io.ReadFull(f, head); err != nil {
		f.Close()
		return nil, fmt.Errorf("прочитать заголовок: %w", err)
	}
	if string(head[:8]) != signature {
		f.Close()
		return nil, ErrNotInfobase
	}
	ver := fmt.Sprintf("%d.%d.%d.%d", head[8], head[9], head[10], head[11])
	// Порт рассчитан на формат 8.3.8.0: в нём размер блока лежит в заголовке.
	// Более старые форматы (8.2.14) живут по другим правилам, и угадывать их
	// мы не будем — это отдельная работа, а не «на всякий случай поддержим».
	if ver != "8.3.8.0" {
		f.Close()
		return nil, fmt.Errorf("%w: версия формата %s (поддерживается 8.3.8.0)", ErrUnsupported, ver)
	}
	r := &reader{f: f, size: st.Size(), format: ver}
	r.blockSz = int(binary.LittleEndian.Uint32(head[20:24]))
	if r.blockSz < 256 || r.blockSz > 1<<20 || r.blockSz%256 != 0 {
		f.Close()
		return nil, fmt.Errorf("%w: размер блока %d", ErrStructure, r.blockSz)
	}
	if r.size%int64(r.blockSz) != 0 {
		f.Close()
		return nil, fmt.Errorf("%w: длина файла %d не кратна блоку %d", ErrStructure, r.size, r.blockSz)
	}
	r.blocks = int(r.size / int64(r.blockSz))
	return r, nil
}

func (r *reader) Close() error { return r.f.Close() }

// block читает блок целиком.
func (r *reader) block(idx int) ([]byte, error) {
	if idx < 0 || idx >= r.blocks {
		return nil, fmt.Errorf("%w: блок %d за пределами файла (всего %d)", ErrStructure, idx, r.blocks)
	}
	buf := make([]byte, r.blockSz)
	if _, err := r.f.ReadAt(buf, int64(idx)*int64(r.blockSz)); err != nil {
		return nil, err
	}
	return buf, nil
}

// cache — блоки объекта, прочитанные один раз.
//
// Без этого списка таблиц на реальной базе (10 708 таблиц) читается десятки
// секунд: каждая таблица — это отдельные 256-байтные чтения из файла. В базе
// на 22 ГБ такие мелочи превращаются в минуты.
type cache struct {
	blocks map[int][]byte
}

// readAhead — сколько блоков читать за один заход. Список таблиц реальной базы
// (10 708 таблиц) разложен по тысячам блоков; чтение по одному на медленном
// диске ВМ превращается в минуту, окном — в секунды. Окно читается только по
// непрерывным блокам: иначе «ускорение» превратится в чтение всего файла.
const readAhead = 64

func (c *cache) get(r *reader, obj *object, i int) ([]byte, error) {
	if c.blocks == nil {
		c.blocks = map[int][]byte{}
	}
	if b, ok := c.blocks[i]; ok {
		return b, nil
	}
	if i < 0 || i >= len(obj.indexes) {
		return nil, fmt.Errorf("%w: блок %d вне объекта", ErrStructure, i)
	}
	// Сколько блоков идут подряд физически.
	n := 1
	for n < readAhead && i+n < len(obj.indexes) &&
		obj.indexes[i+n] == obj.indexes[i]+uint32(n) {
		n++
	}
	buf := make([]byte, n*r.blockSz)
	if _, err := r.f.ReadAt(buf, int64(obj.indexes[i])*int64(r.blockSz)); err != nil {
		return nil, err
	}
	for k := 0; k < n; k++ {
		c.blocks[i+k] = buf[k*r.blockSz : (k+1)*r.blockSz]
	}
	return c.blocks[i], nil
}

// blobBlockCached — те же 256 байт по адресу blobIndex, но через кэш блоков.
func (r *reader) blobBlockCached(c *cache, obj *object, blobIndex uint32) ([]byte, error) {
	perBlock := uint32(r.blockSz >> 8)
	i := int(blobIndex / perBlock)
	b, err := c.get(r, obj, i)
	if err != nil {
		return nil, err
	}
	off := int(blobIndex%perBlock) * 256
	if off+256 > len(b) {
		return nil, fmt.Errorf("%w: blob %d за пределами блока", ErrStructure, blobIndex)
	}
	return b[off : off+256], nil
}

// object — «объект» контейнера: поток данных, разложенный по блокам.
// blobIndex адресует 256-байтные куски: block = index[blob/(block/256)],
// смещение внутри блока = blob%(block/256)*256.
type object struct {
	indexes []uint32
	length  uint64
}

// objectAt разбирает заголовок объекта и список его блоков.
//
// Тип 0xFD1C — блоки перечислены прямо в заголовке; 0x01FD1C — там лежат блоки
// размещения, в которых уже лежит список блоков данных (двухуровневая схема).
// errEmptyObject — объект в потоке пуст (неиспользованный блок). Его пропускают,
// а не считают повреждением: иначе база, где 1С ещё не заполнила часть блоков,
// объявляется неразобранной.
var errEmptyObject = errors.New("объект пуст")

func (r *reader) objectAt(idx int) (*object, error) {
	head, err := r.block(idx)
	if err != nil {
		return nil, err
	}
	kind := binary.LittleEndian.Uint32(head[0:4])
	obj := &object{length: binary.LittleEndian.Uint64(head[16:24])}
	switch kind {
	case 0xFD1C:
		for i := 24; i+4 <= len(head); i += 4 {
			v := binary.LittleEndian.Uint32(head[i : i+4])
			if v == 0 {
				break
			}
			obj.indexes = append(obj.indexes, v)
		}
	case 0x01FD1C:
		for i := 24; i+4 <= len(head); i += 4 {
			place := binary.LittleEndian.Uint32(head[i : i+4])
			if place == 0 {
				break
			}
			blk, err := r.block(int(place))
			if err != nil {
				return nil, err
			}
			for j := 0; j+4 <= len(blk); j += 4 {
				v := binary.LittleEndian.Uint32(blk[j : j+4])
				if v == 0 {
					break
				}
				obj.indexes = append(obj.indexes, v)
			}
		}
	default:
		return nil, fmt.Errorf("%w: тип объекта %#x в блоке %d", ErrStructure, kind, idx)
	}
	if len(obj.indexes) == 0 {
		// Пустой объект — не порча файла, а «здесь ещё нет данных»: 1С так
		// оставляет неиспользованные блоки. info1cd такие записи пропускает.
		return nil, fmt.Errorf("%w: %w: объект в блоке %d пуст", ErrStructure, errEmptyObject, idx)
	}
	return obj, nil
}

// blobBlock читает 256 байт по адресу blobIndex внутри объекта.
func (r *reader) blobBlock(obj *object, blobIndex uint32) ([]byte, error) {
	perBlock := uint32(r.blockSz >> 8)
	i := int(blobIndex / perBlock)
	if i >= len(obj.indexes) {
		return nil, fmt.Errorf("%w: blob %d вне объекта", ErrStructure, blobIndex)
	}
	off := int64(obj.indexes[i])*int64(r.blockSz) + int64(blobIndex%perBlock)*256
	buf := make([]byte, 256)
	if _, err := r.f.ReadAt(buf, off); err != nil {
		return nil, err
	}
	return buf, nil
}

// blob собирает цепочку блоков блоба: [0:4] — следующий блок, [4:6] — размер, дальше данные.
func (r *reader) blob(obj *object, start uint32, length uint32) ([]byte, error) {
	var out bytes.Buffer
	cur := start
	seen := map[uint32]bool{}
	for {
		if seen[cur] {
			return nil, fmt.Errorf("%w: петля в цепочке блоков блоба", ErrStructure)
		}
		seen[cur] = true
		chunk, err := r.blobBlock(obj, cur)
		if err != nil {
			return nil, err
		}
		size := int(binary.LittleEndian.Uint16(chunk[4:6]))
		if size > 250 {
			return nil, fmt.Errorf("%w: длина куска блоба %d", ErrStructure, size)
		}
		if size == 0 {
			break
		}
		out.Write(chunk[6 : 6+size])
		next := binary.LittleEndian.Uint32(chunk[0:4])
		if next == 0 {
			break
		}
		// Потолок нужен и на случай вранья в длине: описание конфигурации —
		// это килобайты, и читать по заявленным гигабайтам нельзя.
		if out.Len() > int(length)+250 || out.Len() > maxBlob {
			return nil, fmt.Errorf("%w: блоб длиннее разумного (%d байт, заявлено %d)", ErrStructure, out.Len(), length)
		}
		cur = next
	}
	return out.Bytes(), nil
}
