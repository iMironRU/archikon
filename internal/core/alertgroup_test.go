package core

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/archikon/archikon/pkg/sdk"
)

func alertDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE D_Alerts (
		id TEXT PRIMARY KEY, alert_class TEXT NOT NULL, alert_type TEXT NOT NULL,
		severity TEXT NOT NULL, source_ref TEXT, payload_json TEXT NOT NULL,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	return db
}

// Упала СУБД — тридцать баз, одна причина: должен быть один алерт со списком,
// а не тридцать одинаковых сообщений, которые дежурный пролистывает.
func TestRaiseGroupedMergesSameReason(t *testing.T) {
	db := alertDB(t)
	ctx := context.Background()
	reason := "источник недоступен для бэкапа: нет соединения с СУБД: подключиться к 192.168.78.121"

	for _, base := range []string{"buh_001", "buh_002", "zup_001"} {
		created, err := RaiseGrouped(ctx, db, Alert{
			Class: sdk.ClassOperational, Type: AlertPreflightRefused, Severity: sdk.SeverityHigh,
			Payload: map[string]any{"reason": reason, "group": reason},
		}, base, GroupWindow)
		if err != nil {
			t.Fatal(err)
		}
		if base == "buh_001" && !created {
			t.Fatal("первая база должна создать алерт")
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM D_Alerts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("алертов %d, ожидался один сводный", n)
	}
	var payload string
	if err := db.QueryRow(`SELECT payload_json FROM D_Alerts`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"buh_001", "buh_002", "zup_001"} {
		if !strings.Contains(payload, base) {
			t.Fatalf("в сводке нет базы %s: %s", base, payload)
		}
	}
	// Повтор той же базы не считается новым событием.
	created, err := RaiseGrouped(ctx, db, Alert{
		Class: sdk.ClassOperational, Type: AlertPreflightRefused, Severity: sdk.SeverityHigh,
		Payload: map[string]any{"reason": reason, "group": reason},
	}, "buh_001", GroupWindow)
	if err != nil || created {
		t.Fatalf("повтор базы не должен плодить событие: created=%v err=%v", created, err)
	}
}

// Своя причина — свой алерт: база без прав не должна прятаться в сводке
// «СУБД недоступна», иначе её починят последней.
func TestRaiseGroupedKeepsDistinctReasons(t *testing.T) {
	db := alertDB(t)
	ctx := context.Background()
	raise := func(reason, base string) {
		if _, err := RaiseGrouped(ctx, db, Alert{
			Class: sdk.ClassOperational, Type: AlertBackupFailed, Severity: sdk.SeverityHigh,
			Payload: map[string]any{"reason": reason, "group": reason},
		}, base, GroupWindow); err != nil {
			t.Fatal(err)
		}
	}
	raise("нет соединения с СУБД: подключиться к 192.168.78.121", "buh_001")
	raise("нет соединения с СУБД: подключиться к 192.168.78.121", "buh_002")
	raise("нет прав на бэкап базы buh_003", "buh_003")

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM D_Alerts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("алертов %d, ожидалось два (сводка + своя причина)", n)
	}
}

// Сводный заголовок называет число баз и не растягивается на весь список.
func TestAlertBodyShowsBaseCount(t *testing.T) {
	bases := []any{}
	for _, b := range []string{"b1", "b2", "b3", "b4", "b5", "b6", "b7"} {
		bases = append(bases, b)
	}
	text := AlertBody(AlertPreflightRefused, map[string]any{
		"reason": "нет соединения с СУБД", "bases": bases,
	})
	if !strings.Contains(text, "баз: 7") {
		t.Fatalf("нет числа баз: %s", text)
	}
	if !strings.Contains(text, "и ещё 2") || strings.Contains(text, "b7") {
		t.Fatalf("список не сокращён: %s", text)
	}
	one := AlertBody(AlertPreflightRefused, map[string]any{
		"reason": "нет соединения с СУБД", "bases": []any{"b1"},
	})
	if strings.Contains(one, "баз:") {
		t.Fatalf("для одной базы сводка не нужна: %s", one)
	}
}

var _ = time.Now
