package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// Прокси для Bot API (v1.47).
//
// api.telegram.org в России недоступен на уровне провайдера: TCP-соединение не
// устанавливается, и канал молчит, хотя интернет у машины есть. Поэтому каналу
// нужен прокси — socks5 (обычная схема: ssh -D или туннель) или http (CONNECT).
//
// Учётные данные прокси — секрет: они лежат в Credentials рядом с токеном, а не
// в описании канала, иначе уехали бы в журнал намерений и в выгрузку экспорта.

// proxySpec — разобранный адрес прокси.
type proxySpec struct {
	url  *url.URL
	auth *proxy.Auth
}

// parseProxy разбирает адрес прокси. Пустая строка — прокси нет (это нормально:
// прямой доступ тоже возможен).
func parseProxy(raw string) (proxySpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return proxySpec{}, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return proxySpec{}, fmt.Errorf("адрес прокси %q не разобрать: укажите socks5://host:порт или http://host:порт", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h", "http", "https":
	default:
		return proxySpec{}, fmt.Errorf("прокси %q: поддерживаются socks5:// и http://", raw)
	}
	if u.Hostname() == "" {
		return proxySpec{}, fmt.Errorf("прокси %q: не указан хост", raw)
	}
	if u.Port() == "" {
		return proxySpec{}, fmt.Errorf("прокси %q: не указан порт", raw)
	}
	spec := proxySpec{url: u}
	if u.User != nil {
		pass, _ := u.User.Password()
		spec.auth = &proxy.Auth{User: u.User.Username(), Password: pass}
	}
	return spec, nil
}

// String — адрес без учётных данных: попадает в текст ошибки и в журнал.
func (s proxySpec) String() string {
	if s.url == nil {
		return ""
	}
	clean := *s.url
	clean.User = nil
	return clean.String()
}

// transport собирает HTTP-транспорт с прокси, если он задан.
//
// Для socks5 нужен DialContext: http.Transport умеет только HTTP-прокси, и
// подсунуть ему socks-адрес значит получить «connection refused» на ровном месте.
func transport(spec proxySpec) (*http.Transport, error) {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          4,
	}
	if spec.url == nil {
		return tr, nil
	}
	switch strings.ToLower(spec.url.Scheme) {
	case "http", "https":
		// http.ProxyURL сам разберётся с логином и паролем из адреса.
		tr.Proxy = http.ProxyURL(spec.url)
	case "socks5", "socks5h":
		dialer, err := proxy.SOCKS5("tcp", spec.url.Host, spec.auth,
			&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second})
		if err != nil {
			return nil, fmt.Errorf("прокси %s: %w", spec, err)
		}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			type result struct {
				conn net.Conn
				err  error
			}
			done := make(chan result, 1)
			go func() {
				c, err := dialer.Dial(network, addr)
				done <- result{c, err}
			}()
			select {
			case r := <-done:
				return r.conn, r.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		// Прокси сам ходит в сеть: HTTP/2 через socks5 не согласуем.
		tr.ForceAttemptHTTP2 = false
		tr.Proxy = nil
	}
	return tr, nil
}

// sendWith — отправка через клиент, собранный под конкретные креды: прокси
// может прийти вместе с токеном, и тогда клиент плагина не подходит.
func (p *Plugin) clientFor(creds Credentials) (*http.Client, error) {
	raw := strings.TrimSpace(creds.Proxy)
	if raw == "" {
		raw = p.cfg.Proxy
	}
	if strings.TrimSpace(raw) == "" {
		return p.client, nil
	}
	spec, err := parseProxy(raw)
	if err != nil {
		return nil, err
	}
	tr, err := transport(spec)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// parseCredentials разбирает секреты канала: токен и (необязательно) прокси.
func parseCredentials(raw []byte) (Credentials, error) {
	var c Credentials
	if len(raw) == 0 {
		return c, ErrNoCreds
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("разобрать секреты канала Telegram: %w", err)
	}
	return c, nil
}

var errNoProxy = errors.New("прокси не задан")
