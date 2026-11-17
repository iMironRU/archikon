package updates

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func manifest(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Канал отвечает — служба говорит «есть новее» и показывает файл, который
// человеку надо скачать (сама она не качает, docs/distribution.md §3).
func TestCheckFindsNewerRelease(t *testing.T) {
	srv := manifest(t, `{"version":"0.3.0","published":"2026-11-20T09:00:00Z","notes":"что нового",
		"assets":[{"name":"archikon-windows-amd64.zip","url":"https://dl.example/archikon-windows-amd64.zip",
		"sha256":"abc","size":42}]}`)
	c := NewChecker(Config{URL: srv.URL, Current: "0.2.0"})
	st := c.Check(context.Background())
	if st.Error != "" {
		t.Fatalf("ошибка проверки: %s", st.Error)
	}
	if !st.Available || st.Latest == nil || st.Latest.Version != "0.3.0" {
		t.Fatalf("новее не найдено: %+v", st)
	}
	if st.Asset == nil || st.Asset.SHA256 != "abc" {
		t.Fatalf("файл выпуска не отдан: %+v", st.Asset)
	}
	if st.Mode != ModeNotify || st.CheckedAt == nil {
		t.Fatalf("состояние не то: %+v", st)
	}
}

// Текущая версия не хуже канала — обновления нет.
func TestCheckSameOrOlderRelease(t *testing.T) {
	srv := manifest(t, `{"version":"0.2.0","assets":[{"name":"a.zip","url":"https://x/a.zip","sha256":"abc"}]}`)
	c := NewChecker(Config{URL: srv.URL, Current: "0.2.0"})
	if st := c.Check(context.Background()); st.Available || st.Asset != nil {
		t.Fatalf("обновление предложено зря: %+v", st)
	}
}

// Канал недоступен или врёт — это поле Error, а не поломка: копии от него не
// зависят, и «нет интернета» не должно ничего останавливать.
func TestCheckUnreachableIsNotFatal(t *testing.T) {
	c := NewChecker(Config{URL: "http://127.0.0.1:1/latest.json", Current: "0.2.0"})
	st := c.Check(context.Background())
	if st.Error == "" {
		t.Fatal("недоступный канал не отмечен ошибкой")
	}
	if st.Available {
		t.Fatal("при недоступном канале предложено обновление")
	}
}

// Манифест без sha256 не принимаем: целостность проверить нечем.
func TestCheckRejectsAssetWithoutHash(t *testing.T) {
	srv := manifest(t, `{"version":"0.3.0","assets":[{"name":"a.zip","url":"https://x/a.zip"}]}`)
	st := NewChecker(Config{URL: srv.URL, Current: "0.2.0"}).Check(context.Background())
	if st.Error == "" || st.Available {
		t.Fatalf("манифест без sha256 принят: %+v", st)
	}
}

// Канал не настроен — проверка выключена (требование закрытых контуров).
func TestNoURLMeansOff(t *testing.T) {
	c := NewChecker(Config{Current: "0.2.0"})
	st := c.Check(context.Background())
	if st.Mode != ModeOff || st.CheckedAt != nil {
		t.Fatalf("без адреса канал не выключен: %+v", st)
	}
	if got := c.SetURL("https://dl.example/latest.json"); got.Mode != ModeNotify {
		t.Fatalf("включение канала не сработало: %+v", got)
	}
}

func TestNewer(t *testing.T) {
	cases := []struct {
		candidate, current string
		want               bool
	}{
		{"0.3.0", "0.2.0", true},
		{"0.2.1", "0.2.0", true},
		{"0.2", "0.2.0", false},
		{"v0.2.0", "0.2.0", false},
		{"0.10.0", "0.9.9", true},
		{"0.3.0-beta1", "0.2.0", true},
		{"0.2.0", "dev", true},
		{"dev", "0.2.0", false},
		{"", "0.2.0", false},
	}
	for _, c := range cases {
		if got := Newer(c.candidate, c.current); got != c.want {
			t.Fatalf("Newer(%q, %q) = %v, ожидалось %v", c.candidate, c.current, got, c.want)
		}
	}
}

// Часы подменяются в тестах — время проверки попадает в ответ API.
func TestCheckedAtUsesClock(t *testing.T) {
	srv := manifest(t, `{"version":"0.3.0","assets":[{"name":"a.zip","url":"https://x/a.zip","sha256":"a"}]}`)
	fixed := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	c := NewChecker(Config{URL: srv.URL, Current: "0.2.0", Now: func() time.Time { return fixed }})
	st := c.Check(context.Background())
	if st.CheckedAt == nil || !st.CheckedAt.Equal(fixed) {
		t.Fatalf("время проверки не то: %+v", st.CheckedAt)
	}
}
