package crypto

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

// Смена passphrase: инстанс открывается новой фразой и не открывается
// старой, а всё, что было завёрнуто до смены, — ключи точек и секреты —
// по-прежнему разворачивается (v1.11).
func TestChangePassphraseKeepsKeysUsable(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "старая фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	seedPoint(t, db, "pt-1")
	dek, wrapped, err := kr.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.SavePointKey(ctx, "pt-1", wrapped); err != nil {
		t.Fatal(err)
	}
	if err := kr.SaveSecret(ctx, ScopeDestination, "dst-1", []byte("ключ бакета")); err != nil {
		t.Fatal(err)
	}

	if err := kr.ChangePassphrase(ctx, "старая фраза", "новая длинная фраза", testKDF); err != nil {
		t.Fatal(err)
	}

	if _, err := Unlock(ctx, db, "старая фраза"); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("старая фраза: %v, ожидался отказ", err)
	}
	reopened, err := Unlock(ctx, db, "новая длинная фраза")
	if err != nil {
		t.Fatalf("новая фраза не открыла инстанс: %v", err)
	}
	got, err := reopened.PointDEK(ctx, "pt-1")
	if err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("ключ точки после смены: %v", err)
	}
	secret, err := reopened.Secret(ctx, ScopeDestination, "dst-1")
	if err != nil || string(secret) != "ключ бакета" {
		t.Fatalf("секрет после смены: %q, %v", secret, err)
	}
}

// Неверная текущая фраза — отказ, и ничего не меняется.
func TestChangePassphraseRequiresCurrent(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "старая фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.ChangePassphrase(ctx, "угадываю", "новая длинная фраза", testKDF); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("ошибка %v, ожидалась ErrWrongPassphrase", err)
	}
	if _, err := Unlock(ctx, db, "старая фраза"); err != nil {
		t.Fatalf("после отказа старая фраза не открывает: %v", err)
	}
}

// После ротации мастер-ключей их несколько, и Unlock разворачивает все одной
// фразой. Смена фразы обязана перезавернуть каждый — иначе инстанс не
// поднимется (ровно поэтому смена фразы — не ротация).
func TestChangePassphraseCoversAllMasters(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "старая фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kr.RotateMaster(ctx, "старая фраза", testKDF); err != nil {
		t.Fatal(err)
	}
	if err := kr.ChangePassphrase(ctx, "старая фраза", "новая длинная фраза", testKDF); err != nil {
		t.Fatal(err)
	}
	reopened, err := Unlock(ctx, db, "новая длинная фраза")
	if err != nil {
		t.Fatalf("новая фраза не развернула все мастер-ключи: %v", err)
	}
	if len(reopened.masters) != 2 {
		t.Fatalf("развёрнуто мастер-ключей %d, ожидалось 2", len(reopened.masters))
	}
}

// Срез KEK после смены — новый, и архив, запечатанный им, открывается новой
// фразой с солью из того же среза: так самобэкап остаётся восстановимым.
func TestKEKSnapshotFollowsPassphrase(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kr, err := Initialize(ctx, db, "старая фраза", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	before, err := kr.KEK()
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.ChangePassphrase(ctx, "старая фраза", "новая длинная фраза", testKDF); err != nil {
		t.Fatal(err)
	}
	after, err := kr.KEK()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before.Salt, after.Salt) || bytes.Equal(before.Key, after.Key) {
		t.Fatal("срез KEK не сменился вместе с фразой")
	}

	var sealed bytes.Buffer
	w, err := after.Seal(&sealed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("состояние инстанса")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenUnderPassphrase(&sealed, "новая длинная фраза", after.Salt, after.Params)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(r)
	if err != nil || string(plain) != "состояние инстанса" {
		t.Fatalf("архив под новым KEK: %q, %v", plain, err)
	}
}
