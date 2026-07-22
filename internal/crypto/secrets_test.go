package crypto

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestSecretRoundTrip(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}

	creds := []byte(`{"user":"archikon","password":"s3cr3t"}`)
	if err := kr.SaveSecret(ctx, ScopeDestination, "dst-1", creds); err != nil {
		t.Fatal(err)
	}

	got, err := kr.Secret(ctx, ScopeDestination, "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, creds) {
		t.Fatalf("прочитано %q", got)
	}

	// На диске — шифротекст: утёкший файл состояния не отдаёт креды.
	var stored []byte
	if err := db.QueryRow(`SELECT encrypted_value FROM S_Secrets`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte("s3cr3t")) {
		t.Fatal("пароль лежит открытым текстом")
	}
}

// Области разделены не для порядка: креды бэкапа на СУБД не должны доставаться
// по идентификатору назначения.
func TestSecretScopesAreSeparate(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.SaveSecret(ctx, ScopeDBBackup, "src-1", []byte("к СУБД")); err != nil {
		t.Fatal(err)
	}

	if _, err := kr.Secret(ctx, ScopeDestination, "src-1"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("секрет достался из чужой области: %v", err)
	}
}

func TestSecretOverwriteKeepsSingleRow(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"первый", "второй"} {
		if err := kr.SaveSecret(ctx, ScopeDestination, "dst-1", []byte(value)); err != nil {
			t.Fatal(err)
		}
	}

	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM S_Secrets`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("записей %d — повторное сохранение плодит строки", rows)
	}
	got, err := kr.Secret(ctx, ScopeDestination, "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "второй" {
		t.Fatalf("прочитано %q", got)
	}
}

// Ротация мастера перезаворачивает и секреты: иначе прежний ключ пришлось бы
// держать живым только ради них.
func TestRotateMasterRewrapsSecrets(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.SaveSecret(ctx, ScopeDestination, "dst-1", []byte("креды")); err != nil {
		t.Fatal(err)
	}

	newFingerprint, err := kr.RotateMaster(ctx, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}

	var fingerprint string
	if err := db.QueryRow(`SELECT master_key_fingerprint FROM S_Secrets`).Scan(&fingerprint); err != nil {
		t.Fatal(err)
	}
	if fingerprint != newFingerprint {
		t.Fatalf("секрет остался на старом мастере %s", fingerprint)
	}

	reopened, err := Unlock(ctx, db, "фраза")
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Secret(ctx, ScopeDestination, "dst-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "креды" {
		t.Fatalf("после ротации прочитано %q", got)
	}
}

func TestDeleteSecret(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.SaveSecret(ctx, ScopeChannel, "ch-1", []byte("токен")); err != nil {
		t.Fatal(err)
	}
	if err := kr.DeleteSecret(ctx, ScopeChannel, "ch-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := kr.Secret(ctx, ScopeChannel, "ch-1"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("удалённый секрет читается: %v", err)
	}
	// Повторное удаление — не ошибка.
	if err := kr.DeleteSecret(ctx, ScopeChannel, "ch-1"); err != nil {
		t.Fatal(err)
	}
}
