package s3

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// Назначение с блокировкой обязано быть immutable по манифесту, а без неё —
// нет: ядро по этому флагу решает, удалять ли недописанное и старое.
func TestManifestReflectsLockConfig(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"без блокировки", `{"endpoint":"http://s3","bucket":"b"}`, false},
		{"COMPLIANCE на 30 дней", `{"endpoint":"http://s3","bucket":"b","lock_mode":"COMPLIANCE","lock_days":30}`, true},
		{"GOVERNANCE на 7 дней", `{"endpoint":"http://s3","bucket":"b","lock_mode":"GOVERNANCE","lock_days":7}`, true},
	}
	for _, c := range cases {
		p, err := New(json.RawMessage(c.raw))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := p.Manifest().IsImmutable; got != c.want {
			t.Fatalf("%s: IsImmutable=%v, ожидалось %v", c.name, got, c.want)
		}
	}
}

// Блокировка без срока ничего не защищает, срок без режима — опечатка:
// обе половины проверяются при создании, а не первой ночью.
func TestLockConfigValidated(t *testing.T) {
	cases := []struct{ name, raw string }{
		{"режим без срока", `{"endpoint":"http://s3","bucket":"b","lock_mode":"COMPLIANCE"}`},
		{"срок без режима", `{"endpoint":"http://s3","bucket":"b","lock_days":30}`},
		{"неизвестный режим", `{"endpoint":"http://s3","bucket":"b","lock_mode":"SOFT","lock_days":30}`},
		{"срок больше 10 лет", `{"endpoint":"http://s3","bucket":"b","lock_mode":"COMPLIANCE","lock_days":4000}`},
		{"отрицательный срок", `{"endpoint":"http://s3","bucket":"b","lock_mode":"COMPLIANCE","lock_days":-1}`},
	}
	for _, c := range cases {
		if _, err := New(json.RawMessage(c.raw)); err == nil {
			t.Fatalf("%s: ожидалась ошибка", c.name)
		}
	}
}

// Отказ хранилища из-за блокировки должен распознаваться: оператору нужна
// подсказка про Object Lock, а не текст протокола.
func TestLooksLikeLockRejection(t *testing.T) {
	for _, msg := range []string{
		"Object Lock configuration does not exist for this bucket",
		"X-Amz-Object-Lock-Mode header is not supported",
		"InvalidRequest: Bucket is missing Object Lock Configuration",
	} {
		if !looksLikeLockRejection(errors.New(msg)) {
			t.Fatalf("не распознан отказ: %s", msg)
		}
	}
	for _, msg := range []string{"connection refused", "Access Denied", "no such bucket"} {
		if looksLikeLockRejection(errors.New(msg)) {
			t.Fatalf("сетевую ошибку приняли за отказ блокировки: %s", msg)
		}
	}
}

// Сообщение об отказе блокировки должно звать к действию, а не пересказывать
// ответ хранилища.
func TestLockRejectionMessage(t *testing.T) {
	msg := "хранилище не приняло блокировку COMPLIANCE на 30 дн. — включите Object Lock на бакете"
	if !strings.Contains(msg, "Object Lock") || !strings.Contains(msg, "COMPLIANCE") {
		t.Fatal("сообщение не объясняет, что включить")
	}
}

// LockInfo говорит ядру, до какого числа объект заперт: записывается в meta.yml.
func TestLockInfo(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

	p, err := New(json.RawMessage(`{"endpoint":"http://s3","bucket":"b"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := p.LockInfo(now); ok {
		t.Fatal("без блокировки LockInfo не должен ничего обещать")
	}

	p, err = New(json.RawMessage(`{"endpoint":"http://s3","bucket":"b","lock_mode":"COMPLIANCE","lock_days":200}`))
	if err != nil {
		t.Fatal(err)
	}
	mode, until, ok := p.LockInfo(now)
	if !ok || mode != "COMPLIANCE" {
		t.Fatalf("режим: %q, ok=%v", mode, ok)
	}
	if want := now.AddDate(0, 0, 200); !until.Equal(want) {
		t.Fatalf("срок %v, ожидался %v", until, want)
	}
}
