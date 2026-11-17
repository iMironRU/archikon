package runtime

import "testing"

// Разрешение адреса СУБД — ответ на вопрос «куда ты стучишься и почему»:
// машина Архикона, сервер приложений 1С и сервер СУБД могут быть тремя
// разными машинами (v1.33).
func TestResolveDB(t *testing.T) {
	cases := []struct {
		name     string
		observed string
		aliases  string
		engine   string
		want     Resolution
	}{
		{
			name:     "локальный адрес разрешается хостом реестра",
			observed: `{"server":"localhost","database":"buh","registry_host":"srv-1c"}`,
			want: Resolution{AppServer: "srv-1c", Observed: "localhost",
				Resolved: "srv-1c", Kind: ResolutionAppServer},
		},
		{
			name:     "порт 1С сохраняется",
			observed: `{"server":"localhost,14330","database":"buh","registry_host":"srv-1c"}`,
			want: Resolution{AppServer: "srv-1c", Observed: "localhost,14330",
				Resolved: "srv-1c,14330", Kind: ResolutionAppServer},
		},
		{
			name:     "сетевое имя не трогаем",
			observed: `{"server":"SRV-SQL","database":"buh","registry_host":"srv-1c"}`,
			want: Resolution{AppServer: "srv-1c", Observed: "SRV-SQL",
				Resolved: "SRV-SQL", Kind: ResolutionAsIs},
		},
		{
			name:     "локальный адрес без хоста реестра остаётся как есть",
			observed: `{"server":".","database":"buh"}`,
			want:     Resolution{Observed: ".", Resolved: ".", Kind: ResolutionAsIs},
		},
		{
			name:     "алиас оператора главнее хоста реестра",
			observed: `{"server":"localhost","database":"buh","registry_host":"srv-1c"}`,
			aliases:  `{"aliases":{"LOCALHOST":"192.168.78.121"}}`,
			want: Resolution{AppServer: "srv-1c", Observed: "localhost",
				Resolved: "192.168.78.121", Kind: ResolutionAlias, Alias: "localhost → 192.168.78.121"},
		},
		{
			name:     "алиас с портом заменяет порт 1С",
			observed: `{"server":"WIN-OLD,1433","database":"buh"}`,
			aliases:  `{"win-old":"10.0.0.5:1533"}`,
			want: Resolution{Observed: "WIN-OLD,1433", Resolved: "10.0.0.5,1533",
				Kind: ResolutionAlias, Alias: "WIN-OLD → 10.0.0.5:1533"},
		},
		{
			name:     "алиас с портом у PostgreSQL — в его форме адреса",
			observed: `{"server":"pg-local","database":"buh"}`,
			aliases:  `{"pg-local":"10.1.0.9:5434"}`,
			engine:   "POSTGRESQL",
			want: Resolution{Observed: "pg-local", Resolved: "10.1.0.9 port=5434",
				Kind: ResolutionAlias, Alias: "pg-local → 10.1.0.9:5434"},
		},
		{
			name:     "локальный адрес PostgreSQL разрешается хостом реестра",
			observed: `{"server":"localhost port=5433","database":"buh","registry_host":"pg-1"}`,
			engine:   "POSTGRESQL",
			want: Resolution{AppServer: "pg-1", Observed: "localhost port=5433",
				Resolved: "pg-1 port=5433", Kind: ResolutionAppServer},
		},
		{
			name:     "файловая база — разрешать нечего",
			observed: "",
			want:     Resolution{},
		},
	}
	for _, c := range cases {
		got, err := ResolveDB(c.observed, c.aliases, c.engine)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Fatalf("%s: получили %+v, ожидали %+v", c.name, got, c.want)
		}
	}
}

// Алиасы принимаются в двух формах: с обёрткой (так пишет PWA) и плоской
// (так удобно писать руками). Ключи сравниваются без регистра.
func TestParseAliasesForms(t *testing.T) {
	for _, raw := range []string{
		`{"aliases":{"WIN-OLD-SQL":"192.168.78.121:1433"}}`,
		`{"WIN-OLD-SQL":"192.168.78.121:1433"}`,
	} {
		got, err := ParseAliases(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if got["win-old-sql"] != "192.168.78.121:1433" {
			t.Fatalf("%s: получили %v", raw, got)
		}
	}
	if got, err := ParseAliases(""); err != nil || got != nil {
		t.Fatalf("пустая настройка: %v %v", got, err)
	}
	if _, err := ParseAliases(`не json`); err == nil {
		t.Fatal("мусор в настройке принят молча")
	}
}

// Собранное подключение уходит в стратегию — значит, оно обязано быть
// валидным JSON, а observed-адрес в нём — разрешённым.
func TestMergeConnDBAliasEndToEnd(t *testing.T) {
	got, err := MergeConnDB(
		`{"server":"WIN-OLD","database":"buh","registry_host":"srv-1c"}`,
		`{"staging":{"sql_server_path":"C:\\stage","local_path":"\\\\srv-1c\\stage"}}`,
		`{"aliases":{"win-old":"192.168.78.121"}}`, "")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"database":"buh","registry_host":"srv-1c","server":"192.168.78.121","staging":{"sql_server_path":"C:\\stage","local_path":"\\\\srv-1c\\stage"}}`
	if got != want {
		t.Fatalf("получили %s\nожидали %s", got, want)
	}
}
