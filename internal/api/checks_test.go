package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/pkg/sdk"
)

// «Проверить доступ» — замер места сейчас; список хранилищ отдаёт последний
// замер (v1.13).
func TestDestinationCheck(t *testing.T) {
	env := newEnv(t, true)
	rec := env.do(t, http.MethodPost, "/api/v1/destinations", operatorToken, map[string]any{
		"name": "Папка", "plugin_type": "local", "endpoint": map[string]string{"path": t.TempDir()},
	})
	id := decode[map[string]string](t, rec)["id"]

	rec = env.do(t, http.MethodPost, "/api/v1/destinations/"+id+"/check", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	res := decode[struct {
		OK    bool      `json:"ok"`
		Space spaceView `json:"space"`
	}](t, rec)
	if !res.OK || res.Space.FreeBytes == nil || res.Space.TotalBytes == nil || *res.Space.TotalBytes <= 0 {
		t.Fatalf("замер: %+v", res)
	}

	rec = env.do(t, http.MethodGet, "/api/v1/destinations", viewerToken, nil)
	var found bool
	for _, d := range decode[[]struct {
		ID    string     `json:"id"`
		Space *spaceView `json:"space"`
	}](t, rec) {
		if d.ID == id {
			found = d.Space != nil && d.Space.FreeBytes != nil
		}
	}
	if !found {
		t.Fatalf("в списке нет замера: %s", rec.Body)
	}
	if rec := env.do(t, http.MethodPost, "/api/v1/destinations/нет/check", operatorToken, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("чужое хранилище: код %d", rec.Code)
	}
}

// probeOnly — стратегия, у которой спрашивают только probe.
type probeOnly struct {
	sdk.MethodStrategy
	result sdk.ProbeResult
}

func (p probeOnly) Probe(context.Context, sdk.ConnectionInfo) (sdk.ProbeResult, error) {
	return p.result, nil
}

// «Проверить подключение» — probe стратегии с учёткой: готов или нет, с
// причиной (v1.13).
func TestSourceCheck(t *testing.T) {
	env := newEnv(t, true)
	seedSource(t, env.db, "src-1", "srv:1433/buh")
	env.server.Methods = func(engine, class string) (sdk.MethodStrategy, string, error) {
		if engine != "MSSQL" || class != sdk.ClassPhysical {
			t.Fatalf("метод подобран для %s/%s", engine, class)
		}
		return probeOnly{result: sdk.ProbeResult{Status: sdk.ProbeDegraded, Reasons: []string{"нет права BACKUP DATABASE"}}},
			"mssql_native", nil
	}

	rec := env.do(t, http.MethodPost, "/api/v1/sources/src-1/check", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body)
	}
	res := decode[struct {
		OK      bool     `json:"ok"`
		Status  string   `json:"status"`
		Reasons []string `json:"reasons"`
		Method  string   `json:"method"`
	}](t, rec)
	if res.OK || res.Status != sdk.ProbeDegraded || len(res.Reasons) != 1 || res.Method != "mssql_native" {
		t.Fatalf("проверка: %+v", res)
	}

	// Итог запомнен и виден в списке баз — как и итог фоновой самопроверки (v1.18).
	rec = env.do(t, http.MethodGet, "/api/v1/sources", viewerToken, nil)
	var readiness *readinessView
	for _, s := range decode[[]struct {
		NativeID  string         `json:"native_id"`
		Readiness *readinessView `json:"readiness"`
	}](t, rec) {
		if s.NativeID == "src-1" {
			readiness = s.Readiness
		}
	}
	if readiness == nil || readiness.OK || readiness.Status != sdk.ProbeDegraded ||
		len(readiness.Reasons) != 1 || readiness.Reasons[0] != "нет права BACKUP DATABASE" || readiness.CheckedAt == nil {
		t.Fatalf("readiness в списке: %+v", readiness)
	}

	if rec := env.do(t, http.MethodPost, "/api/v1/sources/нет/check", operatorToken, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("чужой источник: код %d", rec.Code)
	}
}

// Квитирование — отдельный факт: алерт остаётся в списке, у него появляется
// кто и когда; фильтр по квитированности (v1.13).
func TestAlertAck(t *testing.T) {
	env := newEnv(t, true)
	seedSource(t, env.db, "src-1", "srv:1433/buh")
	for _, a := range []core.Alert{
		{Class: sdk.ClassOperational, Type: core.AlertBackupFailed, Severity: sdk.SeverityHigh, SourceID: "src-1", Payload: map[string]any{}},
		{Class: sdk.ClassGovernance, Type: core.AlertForkCreated, Severity: sdk.SeverityHigh, SourceID: "src-1", Payload: map[string]any{}},
	} {
		if err := core.Raise(context.Background(), env.db, a); err != nil {
			t.Fatal(err)
		}
	}
	rec := env.do(t, http.MethodGet, "/api/v1/alerts?class="+sdk.ClassGovernance, viewerToken, nil)
	gov := decode[[]alertView](t, rec)
	if len(gov) != 1 {
		t.Fatalf("governance: %s", rec.Body)
	}

	rec = env.do(t, http.MethodPost, "/api/v1/alerts/"+gov[0].ID+"/ack", operatorToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("квитирование: код %d: %s", rec.Code, rec.Body)
	}
	// Повтор ничего не меняет.
	if rec := env.do(t, http.MethodPost, "/api/v1/alerts/"+gov[0].ID+"/ack", operatorToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("повторное квитирование: код %d", rec.Code)
	}

	rec = env.do(t, http.MethodGet, "/api/v1/alerts?acked=true", viewerToken, nil)
	acked := decode[[]alertView](t, rec)
	if len(acked) != 1 || acked[0].AckedAt == nil || acked[0].AckedBy != "ARCHIKON_TOKEN_OPERATOR" || acked[0].SourceName != "База src-1" {
		t.Fatalf("квитированные: %+v", acked)
	}
	rec = env.do(t, http.MethodGet, "/api/v1/alerts?acked=false&severity=HIGH", viewerToken, nil)
	if open := decode[[]alertView](t, rec); len(open) != 1 || open[0].Type != core.AlertBackupFailed {
		t.Fatalf("неквитированные: %s", rec.Body)
	}
	// Governance квитирован, но из общего списка не пропал.
	rec = env.do(t, http.MethodGet, "/api/v1/alerts", viewerToken, nil)
	if all := decode[[]alertView](t, rec); len(all) != 2 {
		t.Fatalf("всего алертов %d, ожидалось 2", len(all))
	}
	if rec := env.do(t, http.MethodPost, "/api/v1/alerts/нет/ack", operatorToken, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("чужой алерт: код %d", rec.Code)
	}
}
