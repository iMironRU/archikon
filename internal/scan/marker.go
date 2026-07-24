package scan

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// MarkerFile — имя нашей метки рядом с файловой базой (§6.3).
//
// Это метка-файл, а НЕ маркер внутрь базы: тот инвазивен и по умолчанию
// выключен (§6.2). Метка лежит соседним файлом и несёт нашу идентичность плюс
// путь-на-момент-пометки. Путь в метке ≠ фактический → база переехала или это
// копия, и надо спросить один раз.
const MarkerFile = ".archikon-id"

// Marker — содержимое метки.
type Marker struct {
	NativeID string `json:"native_id"`
	// Path — путь на момент пометки. Сравнение с фактическим отвечает на
	// вопрос «метка помнит другое место?».
	Path string `json:"path"`
}

// ReadMarker читает метку рядом с файловой базой.
// Отсутствие метки — не ошибка: новую базу мы ещё не помечали.
func ReadMarker(dir string) (Marker, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, MarkerFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Marker{}, false, nil
	}
	if err != nil {
		return Marker{}, false, fmt.Errorf("прочитать метку в %s: %w", dir, err)
	}
	var marker Marker
	if err := json.Unmarshal(raw, &marker); err != nil {
		return Marker{}, false, fmt.Errorf("разобрать метку в %s: %w", dir, err)
	}
	if marker.NativeID == "" {
		return Marker{}, false, fmt.Errorf("метка в %s без native_id", dir)
	}
	return marker, true, nil
}

// WriteMarker кладёт метку рядом с базой. Пишем через временный файл: оборванная
// запись не оставит метку с обрубком вместо native_id, по которому мы потом
// приняли бы базу за неизвестную.
func WriteMarker(dir string, marker Marker) error {
	raw, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf("сериализовать метку: %w", err)
	}

	tmp := filepath.Join(dir, MarkerFile+".part")
	if err := os.WriteFile(tmp, raw, 0o640); err != nil {
		return fmt.Errorf("записать метку в %s: %w", dir, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, MarkerFile)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("зафиксировать метку в %s: %w", dir, err)
	}
	return nil
}
