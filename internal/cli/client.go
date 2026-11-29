// Package cli — консоль Архикона: тонкий клиент к локальному HTTP API.
//
// Здесь нет своей логики копирования, проверки или планирования: только запрос,
// разбор ответа и человеческий вывод. Всё, что решает «что делать с базой»,
// живёт в демоне — иначе панель, CLI и оснастка рано или поздно начнут врать
// по-разному (ARCHITECTURE.md, «слои»).
package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Client — клиент API инстанса.
type Client struct {
	Base  string
	Token string
	HTTP  *http.Client
}

// ErrUnauthorized — токен не подошёл или его нет.
var ErrUnauthorized = errors.New("нужен токен оператора: archikon login --token …")

// APIError — отказ инстанса с текстом для человека.
type APIError struct {
	Status int
	Text   string
}

func (e *APIError) Error() string {
	if e.Text == "" {
		return fmt.Sprintf("инстанс ответил %d", e.Status)
	}
	return e.Text
}

// NewClient собирает клиент из окружения и файла конфигурации.
//
// Приоритет: флаги → окружение → файл. Файл нужен, чтобы не держать токен в
// командной строке: он виден всей машине через список процессов.
func NewClient(baseFlag, tokenFlag string) (*Client, error) {
	cfg, _ := loadConfig()
	base := firstNonEmpty(baseFlag, os.Getenv("ARCHIKON_URL"), cfg.Base, "http://127.0.0.1:8787")
	token := firstNonEmpty(tokenFlag, os.Getenv("ARCHIKON_TOKEN"), cfg.Token)
	return &Client{
		Base:  strings.TrimRight(base, "/"),
		Token: token,
		HTTP:  &http.Client{Timeout: 60 * time.Second},
	}, nil
}

// Config — что CLI запоминает между запусками.
type Config struct {
	Base  string `json:"base,omitempty"`
	Token string `json:"token,omitempty"`
}

func configPath() string {
	if p := os.Getenv("ARCHIKON_CLI_CONFIG"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".archikon", "cli.json")
}

func loadConfig() (Config, error) {
	path := configPath()
	if path == "" {
		return Config{}, errors.New("нет домашнего каталога")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// SaveConfig — записать адрес и токен.
func SaveConfig(cfg Config) error {
	path := configPath()
	if path == "" {
		return errors.New("некуда сохранить: нет домашнего каталога")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	// 0600: в файле лежит токен оператора.
	return os.WriteFile(path, raw, 0o600)
}

// Get выполняет GET и разбирает ответ в out.
func (c *Client) Get(path string, out any) error { return c.do(http.MethodGet, path, nil, out) }

// Post выполняет POST с телом body (может быть nil) и разбирает ответ в out.
func (c *Client) Post(path string, body, out any) error {
	return c.do(http.MethodPost, path, body, out)
}

// Put выполняет PUT.
func (c *Client) Put(path string, body, out any) error { return c.do(http.MethodPut, path, body, out) }

func (c *Client) do(method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.Base+"/api/v1"+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("инстанс недоступен по %s: %w", c.Base, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode >= 400 {
		var problem struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &problem)
		return &APIError{Status: resp.StatusCode, Text: problem.Error}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("разобрать ответ инстанса: %w", err)
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
