package mssql

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	mssqldrv "github.com/microsoft/go-mssqldb"
)

// Причина отказа RESTORE идёт первым сообщением, итог — последним: оператор
// должен видеть оба, а классификация (isCallError) — по-прежнему находить номер.
func TestWithServerDetailsKeepsCause(t *testing.T) {
	cause := mssqldrv.Error{Number: 3101, Message: "Exclusive access could not be obtained because the database is in use."}
	final := mssqldrv.Error{Number: 3013, Message: "RESTORE DATABASE is terminating abnormally."}
	final.All = []mssqldrv.Error{cause, final}

	err := fmt.Errorf("восстановить базу buh: %w", withServerDetails(final))
	if !strings.Contains(err.Error(), "Exclusive access") || !strings.Contains(err.Error(), "terminating abnormally") {
		t.Fatalf("в тексте нет причины или итога: %s", err)
	}
	var sqlErr mssqldrv.Error
	if !errors.As(err, &sqlErr) || sqlErr.Number != 3013 {
		t.Fatalf("исходная ошибка драйвера потерялась: %v", err)
	}
}

func TestWithServerDetailsLeavesPlainErrors(t *testing.T) {
	plain := errors.New("нет связи")
	if got := withServerDetails(plain); got != plain {
		t.Fatalf("не ответ сервера изменён: %v", got)
	}
	single := mssqldrv.Error{Number: 18456, Message: "Login failed"}
	if got := withServerDetails(single); got.Error() != single.Error() {
		t.Fatalf("одиночное сообщение изменено: %v", got)
	}
}

// RESTORE поверх базы из сеанса в самой базе невозможен (3102): восстановление
// подключается к master, а координата и учётка остаются прежними.
func TestRestoreConnectsToMaster(t *testing.T) {
	cfg := Config{Server: "SRV-SQL", Port: 1433, Database: "buh"}
	got := dsn(serverLevel(cfg), Credentials{User: "backup"})
	if !strings.Contains(got, "database=master") || strings.Contains(got, "database=buh") {
		t.Fatalf("восстановление подключается не к master: %s", got)
	}
	if cfg.Database != "buh" {
		t.Fatalf("serverLevel испортил исходную настройку: %+v", cfg)
	}
}
