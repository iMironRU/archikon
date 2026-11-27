package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/store"
	"github.com/archikon/archikon/pkg/sdk"
)

type stubSecrets map[string][]byte

func (s stubSecrets) Secret(_ context.Context, scope, ownerRef string) ([]byte, error) {
	value, ok := s[scope+":"+ownerRef]
	if !ok {
		return nil, crypto.ErrSecretNotFound
	}
	return value, nil
}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "archikon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func addDestination(t *testing.T, db *sql.DB, id, pluginType, endpoint string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO R_Destinations
		(id, name, plugin_type, connection_endpoint, capabilities_json)
		VALUES (?,?,?,?,'{}')`, id, "Назначение "+id, pluginType, endpoint); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryBuildsLocalDestination(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	addDestination(t, db, "dst-1", "local", `{"path":`+quote(dir)+`}`)

	reg := NewRegistry(db, stubSecrets{})
	plugin, creds, err := reg.For(context.Background(), "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	if plugin.Manifest().PluginType != sdk.StorageLocal {
		t.Fatalf("поднят плагин %s", plugin.Manifest().PluginType)
	}
	// Папке креды не нужны — их отсутствие не должно ломать задачу.
	if creds != nil {
		t.Fatalf("для папки нашлись креды: %q", creds)
	}
}

func TestRegistryPassesCredentials(t *testing.T) {
	db := openDB(t)
	addDestination(t, db, "dst-1", "local", `{"path":`+quote(t.TempDir())+`}`)

	secrets := stubSecrets{crypto.ScopeDestination + ":dst-1": []byte(`{"user":"archikon"}`)}
	_, creds, err := NewRegistry(db, secrets).For(context.Background(), "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(creds) != `{"user":"archikon"}` {
		t.Fatalf("креды не доехали: %q", creds)
	}
}

func TestRegistryCachesPlugin(t *testing.T) {
	db := openDB(t)
	addDestination(t, db, "dst-1", "local", `{"path":`+quote(t.TempDir())+`}`)
	reg := NewRegistry(db, stubSecrets{})
	ctx := context.Background()

	first, _, err := reg.For(ctx, "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := reg.For(ctx, "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("плагин пересоздаётся на каждый вызов")
	}

	reg.Invalidate("dst-1")
	third, _, err := reg.For(ctx, "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("сброс кэша не подействовал")
	}
}

func TestRegistryUnknownCases(t *testing.T) {
	db := openDB(t)
	addDestination(t, db, "dst-webdav", "webdav", `{"url":"https://dav.example.ru"}`)
	reg := NewRegistry(db, stubSecrets{})
	ctx := context.Background()

	if _, _, err := reg.For(ctx, "dst-нет"); !errors.Is(err, ErrDestinationMissing) {
		t.Fatalf("получено %v, ожидался ErrDestinationMissing", err)
	}
	// Тип без реализации (плагина такого вида нет) — отказ внятный, не паника.
	if _, _, err := reg.For(ctx, "dst-webdav"); !errors.Is(err, ErrUnknownPlugin) {
		t.Fatalf("получено %v, ожидался ErrUnknownPlugin", err)
	}
}

// Новое назначение добавляется регистрацией, ядро при этом не меняется (§9.5).
func TestRegisterAddsPluginType(t *testing.T) {
	db := openDB(t)
	addDestination(t, db, "dst-s3", "s3", `{"bucket":"backups"}`)

	reg := NewRegistry(db, stubSecrets{})
	reg.Register("s3", func(endpoint json.RawMessage) (sdk.StoragePlugin, error) {
		var cfg struct {
			Bucket string `json:"bucket"`
		}
		if err := json.Unmarshal(endpoint, &cfg); err != nil {
			return nil, err
		}
		if cfg.Bucket != "backups" {
			t.Fatalf("фабрика получила %+v", cfg)
		}
		return &stubStorage{}, nil
	})

	plugin, _, err := reg.For(context.Background(), "dst-s3")
	if err != nil {
		t.Fatal(err)
	}
	if !plugin.Manifest().IsImmutable {
		t.Fatal("манифест зарегистрированного плагина потерялся")
	}
}

func TestLocalDestinationRequiresPath(t *testing.T) {
	db := openDB(t)
	addDestination(t, db, "dst-1", "local", `{}`)
	if _, _, err := NewRegistry(db, stubSecrets{}).For(context.Background(), "dst-1"); err == nil {
		t.Fatal("назначение без пути принято")
	}
}

func TestMethodFor(t *testing.T) {
	strategy, name, err := MethodFor("MSSQL", sdk.ClassPhysical)
	if err != nil {
		t.Fatal(err)
	}
	if name != "mssql_native" || strategy.Manifest().ClassType != sdk.ClassPhysical {
		t.Fatalf("подобрана реализация %s (%s)", name, strategy.Manifest().ClassType)
	}

	// Несбыточную комбинацию оператор увидит при настройке, а не через
	// три часа посреди задачи.
	if _, _, err := MethodFor("POSTGRESQL", sdk.ClassSnapshot); !errors.Is(err, ErrNoMethod) {
		t.Fatalf("получено %v, ожидался ErrNoMethod", err)
	}

	// PostgreSQL — логической копией pg_dump (мастер §8.1).
	if _, name, err := MethodFor("POSTGRESQL", sdk.ClassLogical); err != nil || name != "pg_dump" {
		t.Fatalf("для PostgreSQL подобрано %q (%v)", name, err)
	}
}

// Файловая база берётся снимком тома: на Windows через VSS, на Linux — через
// ZFS или копию каталога. На прочих платформах отказ виден при настройке, а не
// посреди ночной задачи (§8.5).
func TestMethodForFileInfobase(t *testing.T) {
	strategy, name, err := methodFor("NONE", sdk.ClassSnapshot, sdk.PlatformWindows, "")
	if err != nil {
		t.Fatal(err)
	}
	if name != "vss" || strategy.Manifest().ClassType != sdk.ClassSnapshot {
		t.Fatalf("подобрана реализация %s (%s)", name, strategy.Manifest().ClassType)
	}
	if _, name, err := methodFor("NONE", sdk.ClassSnapshot, sdk.PlatformLinux, ""); err != nil || name != "vss" {
		t.Fatalf("файловая база на Linux: %v, %q", err, name)
	}
	if _, _, err := methodFor("NONE", sdk.ClassSnapshot, "darwin", ""); !errors.Is(err, ErrNoMethod) {
		t.Fatalf("на macOS снимок файловой базы не должен подбираться: %v", err)
	}
	// Файловую базу BACKUP DATABASE не снять — класс из политики не подходит.
	if _, _, err := methodFor("NONE", sdk.ClassPhysical, sdk.PlatformWindows, ""); !errors.Is(err, ErrNoMethod) {
		t.Fatalf("получено %v, ожидался ErrNoMethod", err)
	}
}

type stubStorage struct{ sdk.StoragePlugin }

func (s *stubStorage) Manifest() sdk.StorageManifest {
	return sdk.StorageManifest{PluginType: "s3", IsImmutable: true}
}

func quote(s string) string {
	out, _ := json.Marshal(s)
	return string(out)
}

// Настройки оператора дополняют подключение, но адрес и имя базы — только
// те, что сообщила 1С (инв. 10): настройкой их не подменить.
func TestMergeConnDB(t *testing.T) {
	got, err := MergeConnDB(`{"server":".\\SQLEXPRESS","database":"buh"}`,
		`{"staging":{"sql_server_path":"C:\\\\stage","local_path":"\\\\\\\\srv-sql\\\\stage"},"server":"подмена"}`, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["server"] != `.\SQLEXPRESS` || cfg["database"] != "buh" {
		t.Fatalf("observed-адрес подменён настройкой: %s", got)
	}
	if cfg["staging"] == nil {
		t.Fatalf("staging из настроек потерян: %s", got)
	}
	if same, _ := MergeConnDB(`{"server":"s","database":"d"}`, "", "", ""); same != `{"server":"s","database":"d"}` {
		t.Fatalf("без настроек подключение изменилось: %s", same)
	}
}

// S3 поднимается из описания назначения; неполное описание — внятный отказ.
func TestS3DestinationBuilds(t *testing.T) {
	db := openDB(t)
	addDestination(t, db, "dst-s3", "s3", `{"endpoint":"https://s3.example.ru","bucket":"backups","prefix":"archikon"}`)
	addDestination(t, db, "dst-s3-bad", "s3", `{"bucket":"backups"}`)
	reg := NewRegistry(db, stubSecrets{})

	plugin, _, err := reg.For(context.Background(), "dst-s3")
	if err != nil {
		t.Fatal(err)
	}
	if plugin.Manifest().PluginType != sdk.StorageS3 {
		t.Fatalf("поднят %s", plugin.Manifest().PluginType)
	}
	if _, _, err := reg.For(context.Background(), "dst-s3-bad"); err == nil {
		t.Fatal("S3 без endpoint поднят")
	}
	// DR-bootstrap поднимает назначение мимо реестра — S3 там тоже должен быть.
	if _, err := BuildStorage(sdk.StorageS3, []byte(`{"endpoint":"https://s3.example.ru","bucket":"b"}`)); err != nil {
		t.Fatalf("DR не поднимет S3: %v", err)
	}
}

// Ограничение скорости — свойство назначения: реестр отдаёт плагин в обёртке
// задачам и проверке, а восстановлению — без неё. Правка ограничения
// подхватывается после сброса кэша.
func TestThrottledDestination(t *testing.T) {
	db := openDB(t)
	addDestination(t, db, "dst-1", "local", `{"path":`+quote(t.TempDir())+`}`)
	if _, err := db.Exec(`UPDATE R_Destinations SET throttle_bps = 8000000 WHERE id = 'dst-1'`); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(db, stubSecrets{})
	ctx := context.Background()

	limited, _, err := reg.For(ctx, "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	raw, _, err := reg.Unthrottled().For(ctx, "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	if limited == raw {
		t.Fatal("ограничение задано, а задачам отдан плагин без обёртки")
	}
	if limited.Manifest() != raw.Manifest() {
		t.Fatal("обёртка изменила манифест назначения")
	}

	if _, err := db.Exec(`UPDATE R_Destinations SET throttle_bps = NULL WHERE id = 'dst-1'`); err != nil {
		t.Fatal(err)
	}
	reg.Invalidate("dst-1")
	plain, _, err := reg.For(ctx, "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	again, _, _ := reg.Unthrottled().For(ctx, "dst-1")
	if plain != again {
		t.Fatal("ограничение снято, а плагин по-прежнему в обёртке")
	}
}

// Только расписание, без обычного ограничения — назначение всё равно в
// обёртке: в окнах скорость ограничена.
func TestScheduleOnlyDestinationIsThrottled(t *testing.T) {
	db := openDB(t)
	addDestination(t, db, "dst-1", "local", `{"path":`+quote(t.TempDir())+`}`)
	if _, err := db.Exec(`UPDATE R_Destinations SET throttle_schedule = ? WHERE id = 'dst-1'`,
		`{"timezone":"UTC","windows":[{"from":"08:00","to":"20:00","bps":10000000}]}`); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(db, stubSecrets{})
	limited, _, err := reg.For(context.Background(), "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	raw, _, _ := reg.Unthrottled().For(context.Background(), "dst-1")
	if limited == raw {
		t.Fatal("расписание задано, а плагин отдан без обёртки")
	}

	// Испорченное расписание — отказ, а не заливка на полной скорости.
	if _, err := db.Exec(`UPDATE R_Destinations SET throttle_schedule = '{"windows":[{"from":"мусор"}]}' WHERE id = 'dst-1'`); err != nil {
		t.Fatal(err)
	}
	reg.Invalidate("dst-1")
	if _, _, err := reg.For(context.Background(), "dst-1"); err == nil {
		t.Fatal("испорченное расписание молча проигнорировано")
	}
}

// Локальный адрес СУБД разрешается хостом реестра: реестр прочитан с сервера
// 1С, и `localhost` в нём — это он, а не машина Архикона (v1.31). Без
// registry_host подключение не меняется: догадка вместо факта недопустима.
func TestMergeConnDBResolvesLocalDBHost(t *testing.T) {
	cases := []struct {
		observed, settings, aliases, engine, want string
	}{
		{`{"server":"localhost","database":"buh","registry_host":"srv-sql"}`, "", "", "",
			`{"database":"buh","registry_host":"srv-sql","server":"srv-sql"}`},
		{`{"server":".","database":"buh","registry_host":"srv-sql"}`, "", "", "",
			`{"database":"buh","registry_host":"srv-sql","server":"srv-sql"}`},
		{`{"server":"localhost,14330","database":"buh","registry_host":"srv-sql"}`, "", "", "",
			`{"database":"buh","registry_host":"srv-sql","server":"srv-sql,14330"}`},
		// Сетевой адрес не трогаем: он и так осмыслен из сегмента Архикона.
		{`{"server":"SRV-SQL","database":"buh","registry_host":"srv-sql"}`, "", "", "",
			`{"server":"SRV-SQL","database":"buh","registry_host":"srv-sql"}`},
		// Без хоста реестра — прежнее поведение байт в байт.
		{`{"server":"localhost","database":"buh"}`, "", "", "",
			`{"server":"localhost","database":"buh"}`},
		// Алиас оператора главнее и хоста реестра, и адреса 1С.
		{`{"server":"localhost","database":"buh","registry_host":"srv-sql"}`,
			"", `{"aliases":{"localhost":"192.168.78.121"}}`, "",
			`{"database":"buh","registry_host":"srv-sql","server":"192.168.78.121"}`},
		// PostgreSQL: порт из алиаса — в форме, которую разберёт стратегия.
		{`{"server":"pg-local","database":"buh"}`, "", `{"pg-local":"10.1.0.9:5434"}`, "POSTGRESQL",
			`{"database":"buh","server":"10.1.0.9 port=5434"}`},
	}
	for _, c := range cases {
		got, err := MergeConnDB(c.observed, c.settings, c.aliases, c.engine)
		if err != nil {
			t.Fatalf("%s: %v", c.observed, err)
		}
		if got != c.want {
			t.Fatalf("MergeConnDB(%s) = %s, ожидалось %s", c.observed, got, c.want)
		}
	}
	// Настройки метода по-прежнему не подменяют observed-адрес.
	got, err := MergeConnDB(`{"server":"localhost","database":"buh","registry_host":"srv-sql"}`,
		`{"staging":{"sql_server_path":"C:\\\\stage","local_path":"\\\\\\\\srv-sql\\\\stage"},"server":"подмена"}`, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["server"] != "srv-sql" {
		t.Fatalf("адрес СУБД подменён не тем: %s", got)
	}
	if cfg["staging"] == nil {
		t.Fatalf("staging из настроек потерян: %s", got)
	}
}
