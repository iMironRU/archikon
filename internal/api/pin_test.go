package api

import (
	"net/http"
	"testing"
)

// Снятие с защиты — отрыв (мастер §10.5, v1.25): живые точки замораживаются,
// последняя проверенная закрепляется; закрепление снимается оператором.
func TestUnprotectFreezesAndPinsLastConfirmed(t *testing.T) {
	env := newEnv(t, true)
	seedPointUnderPolicy(t, env.db, "pol-x")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := env.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// pt-1 — проверенная; pt-2 — свежее, но не проверенная.
	exec(`UPDATE R_RecoveryPoints SET trust_status = 'CONFIRMED', created_at = '2026-10-01 03:00:00' WHERE id = 'pt-1'`)
	exec(`INSERT INTO R_RecoveryPoints
		(id, source_ref, task_ref, class_type, destination_ref, artifact_key,
		 artifact_hash, artifact_size, meta_yml_written, created_at)
		VALUES ('pt-2','src-1','task-1','PHYSICAL','dst-1','sources/src-1/pt-2.bin','hash',100,1,'2026-10-02 03:00:00')`)

	if rec := env.do(t, http.MethodDelete, "/api/v1/sources/src-1/protection", operatorToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("снять с защиты: код %d: %s", rec.Code, rec.Body)
	}
	if n := countRows(t, env, `SELECT COUNT(*) FROM R_RecoveryPoints WHERE source_ref='src-1' AND retention_frozen=1`); n != 2 {
		t.Fatalf("заморожено %d точек, ожидалось 2", n)
	}
	pinned := func(id string) int {
		return countRows(t, env, `SELECT pinned FROM R_RecoveryPoints WHERE id = ?`, id)
	}
	if pinned("pt-1") != 1 || pinned("pt-2") != 0 {
		t.Fatalf("закреплена не последняя проверенная: pt-1=%d pt-2=%d", pinned("pt-1"), pinned("pt-2"))
	}

	// Оператор снимает закрепление и закрепляет другую.
	if rec := env.do(t, http.MethodPut, "/api/v1/points/pt-1/pin", operatorToken, map[string]bool{"pinned": false}); rec.Code != http.StatusOK {
		t.Fatalf("открепить: код %d: %s", rec.Code, rec.Body)
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/points/pt-2/pin", operatorToken, map[string]bool{"pinned": true}); rec.Code != http.StatusOK {
		t.Fatalf("закрепить: код %d: %s", rec.Code, rec.Body)
	}
	if pinned("pt-1") != 0 || pinned("pt-2") != 1 {
		t.Fatal("закрепление не применилось")
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/points/pt-2/pin", viewerToken, map[string]bool{"pinned": false}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer: код %d", rec.Code)
	}
	if rec := env.do(t, http.MethodPut, "/api/v1/points/нет/pin", operatorToken, map[string]bool{"pinned": true}); rec.Code != http.StatusNotFound {
		t.Fatalf("нет точки: код %d", rec.Code)
	}
	exec(`UPDATE R_RecoveryPoints SET artifact_state = 'EXPIRED' WHERE id = 'pt-1'`)
	if rec := env.do(t, http.MethodPut, "/api/v1/points/pt-1/pin", operatorToken, map[string]bool{"pinned": true}); rec.Code != http.StatusConflict {
		t.Fatalf("истёкшая: код %d", rec.Code)
	}
}
