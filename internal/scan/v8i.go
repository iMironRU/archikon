package scan

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"
)

// V8iProvider читает клиентские списки баз.
//
// Это подсказка, а не инвентарь (§6.3): список принадлежит пользователю, и
// отсутствие базы в нём ничего не доказывает. Ценность в том, что он сразу
// даёт путь к файловой базе — без обхода дисков вслепую.
type V8iProvider struct {
	// Files — файлы `ibases.v8i`. Пусто → стандартные места текущего профиля
	// плюс общие списки из `1CEStart.cfg`.
	Files []string
	// ConfigFiles — `1CEStart.cfg`, откуда берутся общие списки (CommonInfoBases).
	ConfigFiles []string
}

func (p *V8iProvider) Name() string { return ProviderV8i }

func (p *V8iProvider) Discover(ctx context.Context) ([]Candidate, error) {
	files := p.Files
	if len(files) == 0 {
		files = defaultV8iFiles()
	}

	configs := p.ConfigFiles
	if configs == nil && len(p.Files) == 0 {
		configs = defaultConfigFiles()
	}
	for _, config := range configs {
		values, err := ReadCfgValues(config, "CommonInfoBases")
		if err != nil {
			return nil, err
		}
		files = append(files, values...)
	}

	seen := map[string]bool{}
	var found []Candidate

	for _, path := range files {
		if err := ctx.Err(); err != nil {
			return found, err
		}
		absolute, err := filepath.Abs(path)
		if err != nil || seen[strings.ToLower(absolute)] {
			continue
		}
		seen[strings.ToLower(absolute)] = true

		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			// Нет клиентского списка — обычное дело на сервере без клиентов.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("прочитать %s: %w", path, err)
		}
		found = append(found, ParseIBases(decodeText(raw))...)
	}
	return found, nil
}

// InfoBase — запись клиентского списка.
type InfoBase struct {
	Name    string
	Connect string
}

// ParseIBases разбирает `ibases.v8i`: секции `[Имя]` с ключами `Connect=`.
func ParseIBases(text string) []Candidate {
	var (
		out     []Candidate
		current InfoBase
	)

	flush := func() {
		if current.Name == "" || current.Connect == "" {
			current = InfoBase{}
			return
		}
		if candidate, ok := candidateFromConnect(current); ok {
			out = append(out, candidate)
		}
		current = InfoBase{}
	}

	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			flush()
			current.Name = strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
		case strings.HasPrefix(strings.ToLower(line), "connect="):
			current.Connect = strings.TrimSpace(line[len("connect="):])
		}
	}
	flush()
	return out
}

// Строка подключения: File="D:\bases\buh"; либо Srvr="srv:1541";Ref="buh";
var (
	rxConnectFile = regexp.MustCompile(`(?i)File\s*=\s*"([^"]*)"`)
	rxConnectSrvr = regexp.MustCompile(`(?i)Srvr\s*=\s*"([^"]*)"`)
	rxConnectRef  = regexp.MustCompile(`(?i)Ref\s*=\s*"([^"]*)"`)
)

func candidateFromConnect(base InfoBase) (Candidate, bool) {
	if match := rxConnectFile.FindStringSubmatch(base.Connect); match != nil {
		coordinate, form := NormalizePath(match[1])
		return Candidate{
			Name:           base.Name,
			Kind:           KindFile,
			Engine:         EngineNone,
			Coordinate:     coordinate,
			CoordinateForm: form,
			Path:           match[1],
			DiscoveredBy:   ProviderV8i,
		}, coordinate != ""
	}

	server := rxConnectSrvr.FindStringSubmatch(base.Connect)
	ref := rxConnectRef.FindStringSubmatch(base.Connect)
	if server == nil || ref == nil {
		return Candidate{}, false
	}

	// Srvr — адрес сервера ПРИЛОЖЕНИЙ, а не СУБД: адрес СУБД клиенту неизвестен.
	// Значит, координата идентичности отсюда не выводится (§5.1 мастера:
	// в контуре идентичности только СУБД-адрес). Такой кандидат годится лишь
	// как повод спросить реестр кластера.
	return Candidate{
		Name:           base.Name,
		Kind:           KindClientServer,
		Engine:         EngineNone,
		Coordinate:     "1c://" + strings.ToLower(server[1]) + "/" + strings.ToLower(ref[1]),
		CoordinateForm: FormSQL,
		DBName:         ref[1],
		DiscoveredBy:   ProviderV8i,
	}, true
}

// ReadCfgValues читает значения ключа из `1CEStart.cfg`.
//
// Файл в UTF-16LE с BOM, и один ключ может встречаться несколько раз.
func ReadCfgValues(path, key string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("прочитать %s: %w", path, err)
	}

	var values []string
	scanner := bufio.NewScanner(strings.NewReader(decodeText(raw)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		equals := strings.Index(line, "=")
		if equals < 0 {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(line[:equals]), key) {
			continue
		}
		if value := strings.TrimSpace(line[equals+1:]); value != "" {
			values = append(values, value)
		}
	}
	return values, nil
}

// decodeText приводит содержимое к строке, распознавая BOM: файлы платформы
// бывают и UTF-8, и UTF-16LE.
func decodeText(raw []byte) string {
	switch {
	case bytes.HasPrefix(raw, []byte{0xFF, 0xFE}):
		return decodeUTF16(raw[2:], false)
	case bytes.HasPrefix(raw, []byte{0xFE, 0xFF}):
		return decodeUTF16(raw[2:], true)
	case bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}):
		return string(raw[3:])
	default:
		return string(raw)
	}
}

func decodeUTF16(raw []byte, bigEndian bool) string {
	if len(raw)%2 != 0 {
		raw = raw[:len(raw)-1]
	}
	units := make([]uint16, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		if bigEndian {
			units = append(units, uint16(raw[i])<<8|uint16(raw[i+1]))
		} else {
			units = append(units, uint16(raw[i+1])<<8|uint16(raw[i]))
		}
	}
	return string(utf16.Decode(units))
}

func defaultV8iFiles() []string {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return nil
	}
	return []string{filepath.Join(appData, "1C", "1CEStart", "ibases.v8i")}
}

func defaultConfigFiles() []string {
	var out []string
	if appData := os.Getenv("APPDATA"); appData != "" {
		out = append(out, filepath.Join(appData, "1C", "1CEStart", "1CEStart.cfg"))
	}
	if allUsers := os.Getenv("ALLUSERSPROFILE"); allUsers != "" {
		out = append(out, filepath.Join(allUsers, "1C", "1CEStart", "1CEStart.cfg"))
	}
	return out
}
