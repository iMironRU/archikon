package oned

import (
	"encoding/binary"
	"testing"
)

// Собирает поток CONFIGSAVE: запись фиксированной длины, имя по UTF-16.
// Поле BINARYDATA — пара «адрес, длина» на смещении 289 (как в реальной схеме).
func buildConfigSave(records ...struct {
	name   string
	void   bool
	length uint32
}) []byte {
	const recordLength = 301
	const binaryDataOffset = 289
	data := make([]byte, recordLength*len(records))
	for i, rec := range records {
		off := i * recordLength
		if rec.void {
			data[off] = 1
			continue
		}
		runes := []rune(rec.name)
		binary.LittleEndian.PutUint16(data[off+1:off+3], uint16(len(runes)))
		for j, r := range runes {
			binary.LittleEndian.PutUint16(data[off+3+j*2:off+5+j*2], uint16(r))
		}
		binary.LittleEndian.PutUint32(data[off+binaryDataOffset:off+binaryDataOffset+4], 1)
		binary.LittleEndian.PutUint32(data[off+binaryDataOffset+4:off+binaryDataOffset+8], rec.length)
	}
	return data
}

type recordFixture = struct {
	name   string
	void   bool
	length uint32
}

// «Обновление не завершено» (#34): решает не наличие таблицы CONFIGSAVE, а
// непустая запись в ней.
func TestConfigSaveHasPending(t *testing.T) {
	const recLen, binOff = 301, 289

	cases := []struct {
		name    string
		records []recordFixture
		want    bool
	}{
		{
			name:    "всё завершено: записи пустые",
			records: []recordFixture{{void: true}, {void: true}, {void: true}},
			want:    false,
		},
		{
			name:    "незавершено: есть запись с именем и данными",
			records: []recordFixture{{void: true}, {name: "0f0e-uuid", length: 4096}},
			want:    true,
		},
		{
			name:    "имя без данных — не считаем",
			records: []recordFixture{{name: "0f0e-uuid", length: 0}},
			want:    false,
		},
		{
			name:    "пустой поток",
			records: nil,
			want:    false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data := buildConfigSave(c.records...)
			if got := configSaveHasPending(data, recLen, binOff); got != c.want {
				t.Fatalf("configSaveHasPending = %v, ожидалось %v", got, c.want)
			}
		})
	}
}
