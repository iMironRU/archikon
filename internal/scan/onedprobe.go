package scan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ConfigProber читает конфигурацию файловой базы через помощника
// archikon-1cdinfo (отдельный исполняемый файл, LGPL-3: порт info1cd).
//
// Почему отдельный процесс, а не пакет: алгоритм разбора 1CD — производная
// работа от LGPL-кода, и такая граница держит лицензию чистой. Побочная
// выгода не меньше: зависший или упавший парсер не может уронить службу
// резервного копирования — у нас таймаут и «нет данных», а не паника.
type ConfigProber struct {
	// Helper — путь к archikon-1cdinfo. Пусто — помощник ищется рядом с
	// исполняемым файлом службы (так его кладёт установщик).
	Helper  string
	Timeout time.Duration

	mu    sync.Mutex
	cache map[string]configCacheEntry
	// disabled — помощника нет: второй раз не ищем и не шумим в журнале.
	disabled bool
}

type configCacheEntry struct {
	info    ConfigInfo
	modTime time.Time
	size    int64
}

// ConfigInfo — то, что удалось узнать о конфигурации базы.
type ConfigInfo struct {
	Name       string `json:"config_name"`
	Version    string `json:"config_version"`
	Incomplete bool   `json:"update_incomplete"`
	// Format и Tables — часть отпечатка базы: по ним две базы с одинаковой
	// конфигурацией различимы (v1.42).
	Format string `json:"format_version"`
	Tables int    `json:"table_count"`
	// FormatError — текст ошибки разбора; имя при этом пустое.
	FormatError string `json:"error"`
}

// Fingerprint — короткая подпись «что это за база» для сравнения при переезде.
// Размер сюда не входит: он меняется каждый день от работы бухгалтерии.
func (c ConfigInfo) Fingerprint() string {
	if c.Name == "" {
		return ""
	}
	return c.Name + "|" + c.Version + "|" + c.Format
}

// Label — «Имя версия» для показа оператору; пустое, если имя не прочиталось.
func (c ConfigInfo) Label() string {
	switch {
	case c.Name == "":
		return ""
	case c.Version == "":
		return c.Name
	default:
		return c.Name + " " + c.Version
	}
}

// helperPath — где искать помощника.
//
// Рядом с самим собой: служба живёт в «C:\Program Files\Archikon», и установщик
// кладёт archikon-1cdinfo.exe туда же. Имя с .exe на Windows и без — на прочих
// платформах (там стенд для разработки, а не продукт).
func (p *ConfigProber) helperPath() string {
	if p.Helper != "" {
		return p.Helper
	}
	name := "archikon-1cdinfo"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		return name
	}
	return filepath.Join(filepath.Dir(exe), name)
}

// Probe читает конфигурацию базы. Второй результат — «данные есть».
//
// Кэш по (путь, mtime, размер): скан идёт регулярно, а база между проходами
// обычно не меняется. Без кэша каждый скан заново распаковывал бы конфигурацию
// всех баз — на 22 ГБ это уже сотни миллисекунд на базу.
func (p *ConfigProber) Probe(ctx context.Context, path string) (ConfigInfo, bool) {
	if path == "" {
		return ConfigInfo{}, false
	}
	st, err := os.Stat(path)
	if err != nil {
		return ConfigInfo{}, false
	}
	p.mu.Lock()
	if p.disabled {
		p.mu.Unlock()
		return ConfigInfo{}, false
	}
	if e, ok := p.cache[path]; ok && e.info.Name != "" &&
		e.modTime.Equal(st.ModTime()) && e.size == st.Size() {
		p.mu.Unlock()
		return e.info, true
	}
	p.mu.Unlock()

	helper := p.helperPath()
	if _, err := os.Stat(helper); err != nil {
		p.mu.Lock()
		p.disabled = true
		p.mu.Unlock()
		return ConfigInfo{}, false
	}

	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, helper, path)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	// Помощник не должен открывать окно на Windows-службе.
	hideWindow(cmd)
	err = cmd.Run()
	if cctx.Err() != nil {
		return ConfigInfo{}, false
	}
	if err != nil {
		// Ненулевой код — не поломка Архикона: база может быть занята или
		// чужого формата. Причину вернём пустой строкой, а не ошибкой скана.
		return ConfigInfo{}, false
	}

	var info ConfigInfo
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		return ConfigInfo{}, false
	}
	if info.Name == "" && info.FormatError == "" {
		return ConfigInfo{}, false
	}
	p.mu.Lock()
	if p.cache == nil {
		p.cache = map[string]configCacheEntry{}
	}
	// Кэш не растёт бесконечно: баз десятки, но за годы путей может стать
	// больше — чистим при переполнении целиком, это дешевле учёта.
	if len(p.cache) > 2000 {
		p.cache = map[string]configCacheEntry{}
	}
	p.cache[path] = configCacheEntry{info: info, modTime: st.ModTime(), size: st.Size()}
	p.mu.Unlock()
	return info, info.Name != ""
}

// ErrNoHelper — помощника нет в поставке (не ошибка работы, а факт).
var ErrNoHelper = errors.New("помощник archikon-1cdinfo не найден")

// Available сообщает, есть ли помощник: экран настроек показывает это прямо,
// чтобы «конфигурация не определяется» не выглядело поломкой.
func (p *ConfigProber) Available() bool {
	if _, err := os.Stat(p.helperPath()); err != nil {
		return false
	}
	return true
}

// String — для журнала: путь и состояние помощника.
func (p *ConfigProber) String() string {
	if p == nil {
		return "нет"
	}
	if !p.Available() {
		return fmt.Sprintf("%s (нет файла)", p.helperPath())
	}
	return strings.TrimSpace(p.helperPath())
}
