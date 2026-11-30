package oned

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// streamIndexes — блоки данных объекта в порядке адресации (по 256 байт).
// Для таблицы это то же самое: записи идут подряд по «плоскому» смещению.
func (r *reader) streamIndexes(block int) (*object, error) {
	obj, err := r.objectAt(block)
	if err != nil {
		if errors.Is(err, errEmptyObject) {
			// Поток ещё не заполнен: записей нет. Это не повод объявлять базу
			// неразобранной — так 1С выглядит у только что созданной базы.
			return &object{}, nil
		}
		return nil, err
	}
	return obj, nil
}

// tableDescriptions возвращает тексты описаний всех таблиц базы.
//
// В формате 8.3.8 список таблиц — поток из 256-байтных кусков: в каждом лежит
// заголовок (следующий кусок и длина данных), а дальше массив 32-битных адресов
// описаний таблиц. Куски чередуются, и адрес может «переехать» через границу:
// если данных ровно 250 байт, последние два байта — начало следующего адреса.
// Это не наша фантазия, а поведение, без которого разбор рассыпается.
func (r *reader) tableDescriptions() ([]string, error) {
	root, err := r.objectAt(2)
	if err != nil {
		return nil, err
	}
	var out []string
	var carry []byte
	seen := map[uint32]bool{}
	c := &cache{}
	page := uint32(1)
	for step := 0; step < 1<<16 && page != 0; step++ {
		if seen[page] {
			// Петля в цепочке — это испорченная база, а не повод крутиться.
			break
		}
		seen[page] = true
		chunk, err := r.blobBlockCached(c, root, page)
		if err != nil {
			return nil, err
		}
		next := binary.LittleEndian.Uint32(chunk[0:4])
		size := int(binary.LittleEndian.Uint16(chunk[4:6]))
		if size > 250 {
			return nil, fmt.Errorf("%w: длина списка таблиц %d", ErrStructure, size)
		}
		data := append(append([]byte{}, carry...), chunk[6:6+size]...)
		// Адрес мог остаться неполным — тогда его хвост уедет в следующий кусок.
		full := len(data) - len(data)%4
		carry = append([]byte{}, data[full:]...)
		for i := 0; i+4 <= full; i += 4 {
			addr := binary.LittleEndian.Uint32(data[i : i+4])
			if addr == 0 {
				continue
			}
			text, err := r.tableTextCached(c, root, addr)
			if err != nil {
				// Одно битое описание не повод не прочитать остальные.
				continue
			}
			out = append(out, text)
		}
		page = next
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: описания таблиц не найдены", ErrStructure)
	}
	return out, nil
}

// tableTextCached читает описание таблицы через кэш блоков.
func (r *reader) tableTextCached(c *cache, root *object, addr uint32) (string, error) {
	var buf bytes.Buffer
	cur := addr
	seen := map[uint32]bool{}
	for step := 0; step < 1<<16 && cur != 0; step++ {
		if seen[cur] {
			break
		}
		seen[cur] = true
		chunk, err := r.blobBlockCached(c, root, cur)
		if err != nil {
			return "", err
		}
		size := int(binary.LittleEndian.Uint16(chunk[4:6]))
		if size > 250 {
			return "", fmt.Errorf("%w: кусок описания таблицы %d", ErrStructure, size)
		}
		buf.Write(chunk[6 : 6+size])
		cur = binary.LittleEndian.Uint32(chunk[0:4])
	}
	return buf.String(), nil
}

// tableText читает описание одной таблицы (цепочка блоков → текст UTF-8).
func (r *reader) tableText(root *object, addr uint32) (string, error) {
	var buf bytes.Buffer
	cur := addr
	seen := map[uint32]bool{}
	for step := 0; step < 1<<16 && cur != 0; step++ {
		if seen[cur] {
			break
		}
		seen[cur] = true
		chunk, err := r.blobBlock(root, cur)
		if err != nil {
			return "", err
		}
		size := int(binary.LittleEndian.Uint16(chunk[4:6]))
		if size > 250 {
			return "", fmt.Errorf("%w: кусок описания таблицы %d", ErrStructure, size)
		}
		buf.Write(chunk[6 : 6+size])
		cur = binary.LittleEndian.Uint32(chunk[0:4])
	}
	return buf.String(), nil
}

// tableSchema — разобранные параметры таблицы, нужные для чтения записей.
type tableSchema struct {
	name            string
	indexObject     int
	indexBlob       int
	recordLength    int
	filenameField   int
	binaryDataStart int
}

var (
	reRecordlock = regexp.MustCompile(`\{Recordlock,(\d+)\}`)
	reFiles      = regexp.MustCompile(`\{Files,(\d+),(\d+),[0-9]+\}`)
	reField      = regexp.MustCompile(`\{(\w+),(\w+),(\d+),(\d+),(\d+),(\w+)\}`)
	reClean      = regexp.MustCompile("[\"\\n\\r\\x00 ]")
)

// parseTableSchema разбирает описание таблицы: где лежат записи, какой они
// длины и по какому смещению в записи стоит ссылка на блоб.
func parseTableSchema(text string) (tableSchema, error) {
	var s tableSchema
	clean := reClean.ReplaceAllString(text, "")
	m := reFiles.FindStringSubmatch(clean)
	if m == nil {
		return s, fmt.Errorf("%w: в описании нет {Files,…}", ErrStructure)
	}
	io1, _ := strconv.Atoi(m[1])
	ib1, _ := strconv.Atoi(m[2])
	s.indexObject, s.indexBlob = io1, ib1

	recordLock := 0
	if rl := reRecordlock.FindStringSubmatch(clean); rl != nil {
		recordLock, _ = strconv.Atoi(rl[1])
	}

	recordLength := 1
	rvSeen := false
	for _, f := range reField.FindAllStringSubmatch(clean, -1) {
		fieldName, fieldType := f[1], f[2]
		nullExists, _ := strconv.Atoi(f[3])
		fieldLength, _ := strconv.Atoi(f[4])
		if fieldType == "RV" {
			rvSeen = true
		}
		size := fieldSize(fieldType, fieldLength)
		if size < 0 {
			return s, fmt.Errorf("%w: неизвестный тип поля %q", ErrStructure, fieldType)
		}
		switch fieldName {
		case "FILENAME":
			s.filenameField = size
		case "BINARYDATA":
			s.binaryDataStart = recordLength
		}
		recordLength += size
		if nullExists == 1 {
			recordLength++
		}
		if !rvSeen && recordLock != 0 {
			recordLength += 8
		}
	}
	if s.filenameField == 0 || s.binaryDataStart == 0 {
		return s, fmt.Errorf("%w: в таблице нет FILENAME или BINARYDATA", ErrStructure)
	}
	s.recordLength = recordLength
	return s, nil
}

// fieldSize — сколько байт в записи занимает поле данного типа.
//
// Размеры взяты ровно такие, как в info1cd (calculateFieldSize): от них зависит
// длина записи и, значит, попадание в границы записей при чтении таблиц.
// Прежняя таблица размеров была приблизительной («N» — 4 или 8 байт, «DT» — 8):
// на CONFIGSAVE это давало сдвиг на 4 байта и мусор вместо имён файлов.
func fieldSize(fieldType string, length int) int {
	switch fieldType {
	case "B":
		return length
	case "L":
		return 1
	case "N":
		return (length + 2) >> 1
	case "NC":
		return length << 1
	case "NVC":
		return (length << 1) + 2
	case "RV":
		return 16
	case "NT":
		return 8
	case "I":
		return 8
	case "DT":
		return 7
	case "T":
		return 8
	case "S", "VS":
		return length + 1
	}
	// Неизвестный тип: длину записи посчитать нельзя, и «на глаз» она даст
	// сдвиг. Возвращаем -1 — описание таблицы будет считаться неразобранным,
	// а не прочитанным неправильно.
	return -1
}

// record — запись таблицы: имя и ссылка на блоб.
type record struct {
	name       string
	blobIndex  uint32
	blobLength uint32
}

// tableData читает весь поток записей таблицы одним куском.
func (r *reader) tableData(s tableSchema) ([]byte, error) {
	obj, err := r.streamIndexes(s.indexObject)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for i := range obj.indexes {
		b, err := r.readDataBlock(obj, i)
		if err != nil {
			if errors.Is(err, errEmptyObject) {
				continue
			}
			return nil, err
		}
		buf.Write(b)
	}
	return buf.Bytes(), nil
}

// utf16le — имя записи в том виде, как оно лежит в потоке: по два байта на символ.
func utf16le(s string) []byte {
	out := make([]byte, 0, len(s)*2)
	for _, r := range s {
		if r > 0xFFFF {
			r = '?'
		}
		out = append(out, byte(r), byte(r>>8))
	}
	return out
}

// findRecord ищет запись по имени в потоке таблицы.
//
// Сканировать все 23 МБ данных CONFIG побайтово (как делают парсеры, которым
// нужны все записи) незачем: нам нужна одна — «root». Поиск по имени — это
// bytes.Index по шаблону UTF-16, то есть проход без разбора.
func findRecord(data []byte, name string) (int, bool) {
	pat := utf16le(name)
	from := 0
	for {
		i := bytes.Index(data[from:], pat)
		if i < 0 {
			return 0, false
		}
		off := from + i
		// Перед именем — флаг и двухбайтовая длина имени.
		for _, back := range []int{3, 2} {
			start := off - back
			if start < 0 || off+2 > len(data) {
				continue
			}
			n := int(binary.LittleEndian.Uint16(data[start+back-2 : start+back]))
			if n != len([]rune(name)) {
				continue
			}
			if data[start] != 0 && data[start] != 1 {
				continue
			}
			return start, true
		}
		from = off + 2
	}
}

// recordName читает имя записи по её смещению.
func recordName(data []byte, off int) (string, bool) {
	if off+3 > len(data) {
		return "", false
	}
	n := int(binary.LittleEndian.Uint16(data[off+1 : off+3]))
	if n < 1 || n > 128 || off+3+n*2 > len(data) {
		return "", false
	}
	return decodeUTF16(data[off+3 : off+3+n*2]), true
}

// blobRef ищет в записи пару «адрес блоба, длина» и ПРОВЕРЯЕТ её распаковкой.
//
// Смещение поля BINARYDATA зависит от состава таблицы, поэтому не считаем его
// по типам полей, а перебираем хвост записи: подходит только та пара, из
// которой действительно получается текст описания. Ошибка перебора стоит
// нескольких чтений и не может «тихо» дать неверное имя.
func (r *reader) blobRef(data []byte, off int, blobObj *object) (record, bool, error) {
	name, ok := recordName(data, off)
	if !ok {
		return record{}, false, nil
	}
	// Пара «адрес, длина» лежит в хвосте записи: поле BINARYDATA идёт последним
	// перед служебными. Точное смещение зависит от набора полей таблицы, поэтому
	// перебираем окно и принимаем только то, что распаковывается в текст.
	lo := off + 3 + len(utf16le(name))
	hi := lo + 320
	if hi > len(data) {
		hi = len(data)
	}
	for at := lo; at+8 <= hi; at++ {
		idx := binary.LittleEndian.Uint32(data[at : at+4])
		ln := binary.LittleEndian.Uint32(data[at+4 : at+8])
		if idx == 0 || ln == 0 || ln > 1<<24 {
			continue
		}
		buf, err := r.blobData(blobObj, idx, ln)
		if err != nil || len(buf) == 0 {
			continue
		}
		if buf[0] == 0xEF || buf[0] == '{' {
			return record{name: name, blobIndex: idx, blobLength: ln}, true, nil
		}
	}
	return record{name: name}, false, nil
}

// blobData собирает блоб по его адресу и распаковывает (raw deflate).
func (r *reader) blobData(blobObj *object, addr, length uint32) ([]byte, error) {
	raw, err := r.blob(blobObj, addr, length)
	if err != nil {
		return nil, err
	}
	fr := flate.NewReader(bytes.NewReader(raw))
	defer fr.Close()
	var out bytes.Buffer
	if _, err := io.Copy(&out, io.LimitReader(fr, 64<<20)); err != nil {
		return nil, fmt.Errorf("распаковать блоб: %w", err)
	}
	return out.Bytes(), nil
}

func decodeUTF16(b []byte) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u = append(u, binary.LittleEndian.Uint16(b[i:i+2]))
	}
	return string(utf16.Decode(u))
}

// rootLink — что говорит корневая запись CONFIG: ссылка на следующую запись и
// признак «база изменена конфигуратором».
var reRootLink = regexp.MustCompile(`\{\d+,([0-9a-fA-F-]{36}),(.*)\}`)

// configFromTable достаёт имя и версию конфигурации из таблицы CONFIG.
func (r *reader) configFromTable(s tableSchema) (name, version string, modified, incomplete bool, err error) {
	t0 := time.Now()
	data, err := r.tableData(s)
	if err != nil {
		return "", "", false, false, err
	}
	blobObj, err := r.streamIndexes(s.indexBlob)
	if err != nil {
		return "", "", false, false, err
	}
	if os.Getenv("ARCHIKON_1CDINFO_TIMING") != "" {
		fmt.Fprintf(os.Stderr, "данные CONFIG: %d байт за %v\n", len(data), time.Since(t0))
	}
	rootOff, ok := findRecord(data, "root")
	if !ok {
		return "", "", false, false, fmt.Errorf("%w: в таблице нет записи root", ErrStructure)
	}
	root, ok, err := r.blobRef(data, rootOff, blobObj)
	if err != nil {
		return "", "", false, false, err
	}
	if !ok {
		return "", "", false, false, fmt.Errorf("%w: у записи root нет ссылки на данные", ErrStructure)
	}
	rootText, err := r.blobData(blobObj, root.blobIndex, root.blobLength)
	if err != nil {
		return "", "", false, false, err
	}
	rawText := strings.TrimPrefix(string(rootText), "\ufeff")
	if os.Getenv("ARCHIKON_1CDINFO_DUMP") != "" {
		dump := rawText
		if len(dump) > 900 {
			dump = dump[:900]
		}
		fmt.Fprintf(os.Stderr, "root: %q\n", dump)
	}
	clean := reClean.ReplaceAllString(rawText, "")
	// В части баз корневая запись сама содержит шапку конфигурации — короткую:
	// имя есть, версии нет. Полный объект конфигурации лежит в записи, имя
	// которой совпадает с GUID из этой шапки, — там же поставщик и версия.
	if inlineName, _, _ := parseConfigInfo(rawText); inlineName != "" {
		if g := reAnyGUID.FindString(rawText); g != "" {
			if goff, ok := findRecord(data, g); ok {
				if grec, ok, _ := r.blobRef(data, goff, blobObj); ok {
					if gbuf, err := r.blobData(blobObj, grec.blobIndex, grec.blobLength); err == nil {
						n2, v2, inc2 := parseConfigInfo(string(gbuf))
						if v2 != "" {
							return inlineName, v2, modified, inc2, nil
						}
						if n2 == "" && inc2 {
							return inlineName, "", modified, inc2, nil
						}
					}
				}
			}
		}
		return inlineName, "", modified, false, nil
	}
	m := reRootLink.FindStringSubmatch(clean)
	if m == nil {
		snippet := clean
		if len(snippet) > 120 {
			snippet = snippet[:120]
		}
		return "", "", false, false, fmt.Errorf("%w: корневая запись без ссылки: %q", ErrStructure, snippet)
	}
	modified = m[2] != ""

	nextOff, ok := findRecord(data, m[1])
	if !ok {
		return "", "", modified, false, fmt.Errorf("%w: нет записи %s", ErrStructure, m[1])
	}
	next, ok, err := r.blobRef(data, nextOff, blobObj)
	if err != nil {
		return "", "", modified, false, err
	}
	if !ok {
		return "", "", modified, false, fmt.Errorf("%w: у записи %s нет данных", ErrStructure, m[1])
	}
	info, err := r.blobData(blobObj, next.blobIndex, next.blobLength)
	if err != nil {
		return "", "", modified, false, err
	}
	name, version, incomplete = parseConfigInfo(string(info))
	if name == "" {
		return "", "", modified, incomplete, fmt.Errorf("%w: имя конфигурации не найдено", ErrStructure)
	}
	return name, version, modified, incomplete, nil
}

// Имя и версия конфигурации в описании лежат не «полями», а в потоке
// вложенных блоков: имя — сразу за блоком {0,0,<guid>}, версия — за строкой
// поставщика. Оба шаблона проверены на реальных базах; если формат изменится,
// поля просто останутся пустыми, а скан не сломается.
var (
	// Вид 1 (база, где корневая запись ссылается на следующую):
	//   {2,<guid>,<маркер>} → в следующей записи {0,0,<guid>},"ИмяКонфигурации"
	reConfigNameLinked = regexp.MustCompile(`\{0,0,[0-9a-fA-F-]{36}\},"([^"]*)"`)
	// Вид 2 (корневая запись сама содержит шапку конфигурации):
	//   {1,0,<guid>},"Силуэт",{1,"ru","Силуэт"},"",0,0,<guid>
	reConfigNameInline = regexp.MustCompile(`\{1,0,[0-9a-fA-F-]{36}\},"([^"]*)"`)
	// Версия — строка вида «1.2.3» в кавычках, за которой идёт ещё одна строка:
	//   ,"Фирма ""1С""","3.0.132.34","http://downloads.v8.1c.ru/…"
	//   ,"Поставщик","1.1",""
	// Требуем минимум «мажор.минор», иначе под шаблон попал бы год или счётчик.
	reConfigVersion = regexp.MustCompile(`"(\d+\.\d+(?:\.\d+){0,2})","`)
)

// configSavePending — «обновление конфигурации не завершено».
//
// 1С пишет в таблицу CONFIGSAVE промежуточный файл конфигурации и убирает его,
// когда обновление завершилось. Осталась запись с именем — значит база стоит
// посреди обновления: копию снять можно, но восстановление вернёт базу в это же
// промежуточное состояние. Так это определяет info1cd
// (testUpdateNotCompleted_8_3_8) — наш порт этот шаг пропускал.
func (r *reader) configSavePending(tables []string) bool {
	for _, text := range tables {
		if tableName(text) != "CONFIGSAVE" {
			continue
		}
		schema, err := parseTableSchema(text)
		if err != nil || schema.recordLength <= 0 {
			return false
		}
		data, err := r.tableData(schema)
		if err != nil || len(data) == 0 {
			return false
		}
		return configSaveHasPending(data, schema.recordLength, schema.binaryDataStart)
	}
	return false
}

// configSaveHasPending — есть ли в потоке CONFIGSAVE непустая запись.
//
// Пустая запись — это флаг 1 (место в потоке есть, данных нет) или запись без
// имени: так выглядит нормальная база, где всё обновление завершилось.
// Незавершённое обновление — запись с именем файла и непустыми данными.
func configSaveHasPending(data []byte, recordLength, binaryDataOffset int) bool {
	if recordLength <= 0 {
		return false
	}
	for off := 0; off+recordLength <= len(data); off += recordLength {
		if data[off] == 1 {
			continue
		}
		name, ok := recordName(data, off)
		if !ok || strings.TrimSpace(name) == "" || name[0] == 0 {
			continue
		}
		if binaryDataOffset > 0 && off+binaryDataOffset+8 <= len(data) {
			length := binary.LittleEndian.Uint32(data[off+binaryDataOffset+4 : off+binaryDataOffset+8])
			if length == 0 {
				continue
			}
		}
		return true
	}
	return false
}

// parseConfigInfo вытаскивает имя и версию конфигурации из распакованного описания.
func parseConfigInfo(info string) (name, version string, incomplete bool) {
	clean := strings.TrimPrefix(info, "\ufeff")
	for _, re := range []*regexp.Regexp{reConfigNameLinked, reConfigNameInline} {
		if m := re.FindStringSubmatch(clean); m != nil {
			name = strings.TrimSpace(m[1])
			break
		}
	}
	if m := reConfigVersion.FindStringSubmatch(clean); m != nil {
		version = m[1]
	}
	return name, version, incomplete
}

// readDataBlock — блок данных объекта по его номеру в списке.
func (r *reader) readDataBlock(obj *object, idx int) ([]byte, error) {
	if idx < 0 || idx >= len(obj.indexes) {
		return nil, fmt.Errorf("%w: блок записи %d вне потока", ErrStructure, idx)
	}
	return r.block(int(obj.indexes[idx]))
}
