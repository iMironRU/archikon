package telegram

import (
	"strings"
	"testing"
)

// Прокси в настройках канала: socks5 и http, учётные данные — только в секретах.
func TestParseProxy(t *testing.T) {
	ok := []string{
		"",
		"socks5://10.0.0.5:1080",
		"socks5h://proxy.local:1080",
		"http://proxy.local:3128",
		"http://user:pass@proxy.local:3128",
	}
	for _, raw := range ok {
		if _, err := parseProxy(raw); err != nil {
			t.Errorf("%q: неожиданная ошибка %v", raw, err)
		}
	}
	bad := []string{
		"10.0.0.5:1080",     // без схемы
		"socks5://10.0.0.5", // без порта
		"ftp://10.0.0.5:21", // неподдерживаемая схема
		"socks5://:1080",    // без хоста
	}
	for _, raw := range bad {
		if _, err := parseProxy(raw); err == nil {
			t.Errorf("%q: ожидалась ошибка, её нет", raw)
		}
	}
}

// Пароль прокси не должен попадать ни в текст ошибки, ни в журнал.
func TestProxySpecHidesCredentials(t *testing.T) {
	spec, err := parseProxy("socks5://user:supersecret@10.0.0.5:1080")
	if err != nil {
		t.Fatal(err)
	}
	if got := spec.String(); strings.Contains(got, "supersecret") {
		t.Fatalf("в строке прокси остался пароль: %s", got)
	}
	if spec.auth == nil || spec.auth.User != "user" || spec.auth.Password != "supersecret" {
		t.Fatalf("учётные данные прокси разобраны неверно: %+v", spec.auth)
	}
}

// socks5 идёт через DialContext, http — через обычный Proxy: перепутать значит
// получить «connection refused» на ровном месте.
func TestTransportForSchemes(t *testing.T) {
	spec, err := parseProxy("socks5://10.0.0.5:1080")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := transport(spec)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Proxy != nil {
		t.Fatal("для socks5 выставлен HTTP-прокси")
	}
	if tr.DialContext == nil {
		t.Fatal("для socks5 не задан DialContext")
	}

	hs, err := parseProxy("http://proxy.local:3128")
	if err != nil {
		t.Fatal(err)
	}
	htr, err := transport(hs)
	if err != nil {
		t.Fatal(err)
	}
	if htr.Proxy == nil {
		t.Fatal("для http-прокси не выставлен Proxy")
	}
}

// Без прокси работает прежний путь: переменные окружения, без своих DialContext.
func TestTransportWithoutProxy(t *testing.T) {
	spec, err := parseProxy("")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := transport(spec)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Proxy == nil {
		t.Fatal("без прокси должен остаться ProxyFromEnvironment")
	}
}
