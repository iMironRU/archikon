// Package updates — сведения о новых выпусках Архикона.
//
// Основание: docs/distribution.md §3. Продукт распространяется, поэтому канал
// обновлений не может зависеть ни от нашего хранилища секретов, ни от GitHub-
// токена на машине заказчика: служба читает обычный HTTPS-манифест по адресу,
// который задал оператор.
//
// Служба НИЧЕГО не скачивает и не ставит — только сообщает. Причина не в
// лени: exe, тихо скачанный службой в общий каталог, антивирус заказчика
// считает подозрительным, и запускать его всё равно должен человек с UAC.
package updates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultFeed — адрес манифеста по умолчанию: канал поставки Архикона.
// Решение 17.11.2026 — наш хостинг-хаб (docs/distribution.md §5).
const DefaultFeed = "https://dl.ubitek.ru/archikon/latest.json"

// Режимы. off — не проверять вовсе (требование закрытых контуров).
const (
	ModeOff    = "off"
	ModeNotify = "notify"
)

// Asset — файл выпуска. SHA256 обязателен: без него целостность не проверить.
type Asset struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size,omitempty"`
}

// Release — манифест выпуска (latest.json), docs/distribution.md §3.
type Release struct {
	Version   string    `json:"version"`
	Published time.Time `json:"published"`
	Notes     string    `json:"notes,omitempty"`
	Assets    []Asset   `json:"assets"`
	// Signature — подпись манифеста, если выпуск подписан не Authenticode,
	// а ключом (Ed25519). Служба её не проверяет: проверка подлинности —
	// дело установщика, который ставит файл с UAC.
	Signature string `json:"signature,omitempty"`
}

// State — что известно о выпусках; отдаётся в GET /api/v1/updates.
type State struct {
	Current   string     `json:"current"`
	URL       string     `json:"url,omitempty"`
	Mode      string     `json:"mode"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	Error     string     `json:"error,omitempty"`
	// Latest — последний прочитанный выпуск (даже если он не новее текущего:
	// оператору полезно видеть, что канал отвечает).
	Latest *Release `json:"latest,omitempty"`
	// Available — в канале версия новее установленной.
	Available bool `json:"available"`
	// Asset — файл, который надо скачать; пусто, если обновления нет.
	Asset *Asset `json:"asset,omitempty"`
}

// Config — откуда и о чём спрашивать.
type Config struct {
	// URL — адрес манифеста. Пусто — канал не настроен.
	URL string
	// Current — версия этого бинарника («dev» у сборки из исходников).
	Current string
	// Client — HTTP-клиент; nil — с таймаутом по умолчанию.
	Client *http.Client
	// Now — подмена часов в тестах.
	Now func() time.Time
}

// Checker помнит последний результат и не ходит в сеть без нужды.
type Checker struct {
	cfg Config

	mu    sync.Mutex
	state State
}

// NewChecker — проверялка с состоянием «ничего не проверяли».
func NewChecker(cfg Config) *Checker {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	mode := ModeNotify
	url := strings.TrimSpace(cfg.URL)
	if url == "" {
		mode = ModeOff
	}
	return &Checker{cfg: cfg, state: State{Current: cfg.Current, URL: url, Mode: mode}}
}

// State — последний известный результат.
func (c *Checker) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// Check читает манифест и сравнивает версии.
//
// Ошибка сети или разбора — это поле Error в состоянии, а не отказ операции:
// недоступный канал не должен ничего ломать, копии от него не зависят.
func (c *Checker) Check(ctx context.Context) State {
	c.mu.Lock()
	url := c.state.URL
	c.mu.Unlock()
	if url == "" {
		return c.State()
	}

	release, err := fetch(ctx, c.cfg.Client, url)
	now := c.cfg.Now().UTC()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.CheckedAt = &now
	if err != nil {
		c.state.Error = err.Error()
		return c.state
	}
	c.state.Error = ""
	c.state.Latest = &release
	c.state.Available = Newer(release.Version, c.cfg.Current)
	c.state.Asset = nil
	if c.state.Available {
		if asset := pickAsset(release.Assets); asset != nil {
			c.state.Asset = asset
		}
	}
	return c.state
}

// SetURL меняет адрес канала (оператор правит настройку).
func (c *Checker) SetURL(url string) State {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.URL = strings.TrimSpace(url)
	c.state.Mode = ModeNotify
	if c.state.URL == "" {
		c.state.Mode = ModeOff
		c.state.Latest = nil
		c.state.Available = false
		c.state.Asset = nil
	}
	return c.state
}

// pickAsset — файл для Windows x64. Имя фиксировано выпуском; берём первый,
// если имя не совпало, — оператору всё равно нужен один архив.
func pickAsset(assets []Asset) *Asset {
	for i := range assets {
		if assets[i].Name == "archikon-windows-amd64.zip" {
			return &assets[i]
		}
	}
	if len(assets) > 0 {
		return &assets[0]
	}
	return nil
}

func fetch(ctx context.Context, client *http.Client, url string) (Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Release{}, fmt.Errorf("адрес канала: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Release{}, fmt.Errorf("прочитать %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("канал ответил %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Release{}, fmt.Errorf("прочитать ответ канала: %w", err)
	}
	var release Release
	if err := json.Unmarshal(body, &release); err != nil {
		return Release{}, fmt.Errorf("разобрать манифест выпуска: %w", err)
	}
	if release.Version == "" {
		return Release{}, errors.New("в манифесте нет версии")
	}
	for _, a := range release.Assets {
		if a.SHA256 == "" {
			return Release{}, fmt.Errorf("у файла %s нет sha256: целостность не проверить", a.Name)
		}
	}
	return release, nil
}

// Newer — версия candidate новее current.
//
// Сравнение не строгий semver: версия — числа через точку, недостающие
// считаются нулями («0.3» = «0.3.0»). «dev» (сборка из исходников) младше
// любой выпущенной версии: разработчику полезно видеть канал.
func Newer(candidate, current string) bool {
	c := parseVersion(candidate)
	cur := parseVersion(current)
	if len(cur) == 0 {
		return len(c) > 0
	}
	for i := 0; i < len(c) || i < len(cur); i++ {
		var a, b int
		if i < len(c) {
			a = c[i]
		}
		if i < len(cur) {
			b = cur[i]
		}
		if a != b {
			return a > b
		}
	}
	return false
}

func parseVersion(v string) []int {
	v = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), "v"))
	if v == "" || strings.EqualFold(v, "dev") {
		return nil
	}
	// Отбрасываем предвыпуск и сборку: «0.3.0-beta1+abcd» → «0.3.0».
	for _, sep := range []string{"-", "+"} {
		if i := strings.Index(v, sep); i > 0 {
			v = v[:i]
		}
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}
