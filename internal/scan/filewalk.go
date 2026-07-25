package scan

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// FileWalkProvider обходит каталоги в поисках файловых баз.
//
// Самый дорогой способ и единственный, который ничего не требует от среды.
// Клиентский список (§6.3) обычно даёт то же самое дешевле, но он неполон:
// база, которую никто не открывал с этой машины, есть только на диске.
type FileWalkProvider struct {
	// Roots — где искать. Локальные пути и UNC-шары.
	Roots []string
	// MaxDepth ограничивает глубину: 0 — без ограничения.
	// Обход всего диска с сетевых шар может идти часами.
	MaxDepth int
}

// DatabaseFile — обычное имя файла базы. Ищем всё же по расширению (§6.3):
// имя переживает переименование не всегда, а расширение задаёт платформа.
const DatabaseFile = "1Cv8.1CD"

// DatabaseExt — расширение файловой базы 1С.
const DatabaseExt = ".1CD"

func (p *FileWalkProvider) Name() string { return ProviderFileWalk }

func (p *FileWalkProvider) Discover(ctx context.Context) ([]Candidate, error) {
	var found []Candidate

	for _, root := range p.Roots {
		if _, err := os.Stat(root); err != nil {
			// Недоступный корень пропускаем: отключённая шара не должна
			// отменять обход остальных.
			continue
		}
		rootDepth := depthOf(root)

		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil {
				// Нет прав на подкаталог — не повод бросать весь обход.
				if entry != nil && entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if entry.IsDir() {
				if p.MaxDepth > 0 && depthOf(path)-rootDepth >= p.MaxDepth {
					return fs.SkipDir
				}
				return nil
			}
			if !strings.EqualFold(filepath.Ext(entry.Name()), DatabaseExt) {
				return nil
			}
			// Отсекаем служебные .1CD платформы: кэши клиента (vrs-cache,
			// cgf-cache в AppData\Local\1C) — это не базы. Иначе обход широкого
			// корня заведёт десяток мусорных источников. Признак найден на
			// живой машине (§6.3: TODO про чтение заголовка — пока по пути).
			if isServiceArtifact(path) {
				return nil
			}

			// Координата базы — каталог, а не сам файл: имя файла у всех
			// файловых баз одинаковое, различает их место.
			dir := filepath.Dir(path)
			coordinate, form := NormalizePath(dir)
			found = append(found, Candidate{
				Name:           filepath.Base(dir),
				Kind:           KindFile,
				Engine:         EngineNone,
				Coordinate:     coordinate,
				CoordinateForm: form,
				Path:           dir,
				DiscoveredBy:   ProviderFileWalk,
			})
			// Внутри базы искать нечего.
			return fs.SkipDir
		})
		if err != nil && ctx.Err() != nil {
			return found, err
		}
		if err != nil {
			return found, fmt.Errorf("обойти %s: %w", root, err)
		}
	}
	return found, nil
}

func depthOf(path string) int {
	return strings.Count(filepath.ToSlash(filepath.Clean(path)), "/")
}

// isServiceArtifact распознаёт служебные .1CD платформы, не являющиеся базами.
//
// Эмпирика (найдено на живой машине): клиент 1С держит кэши в
// AppData\Local\1C\1cv8\{guid}\...\vrs-cache\cache.1CD и .../cgf-cache/1Cv8.1CD.
// Признаки — имя cache.1CD и родительский каталог, оканчивающийся на «-cache»,
// плюс рантайм-путь платформы. Боевая файловая база так не лежит.
func isServiceArtifact(path string) bool {
	slashed := strings.ToLower(filepath.ToSlash(path))

	if strings.HasSuffix(slashed, "/cache.1cd") {
		return true // кэш версий клиента
	}

	parent := strings.ToLower(filepath.Base(filepath.Dir(path)))
	if strings.HasSuffix(parent, "-cache") {
		return true // vrs-cache, cgf-cache и подобные
	}

	// Рантайм-каталог платформы: базы там не хранят, только служебное.
	if strings.Contains(slashed, "/appdata/local/1c/1cv8/") ||
		strings.Contains(slashed, "/appdata/roaming/1c/1cv8/") {
		return true
	}
	return false
}
