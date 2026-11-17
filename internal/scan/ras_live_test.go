//go:build manual

package scan

import (
	"context"
	"testing"
	"time"

	rclient "github.com/khorevaa/ras-client"
)

// TestRasLive — ручная проверка RasProvider против живого ras (go test -tags manual -run TestRasLive -v).
func TestRasLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Прямая проверка протокола в Go: кластеры + краткий список баз.
	client := rclient.NewClient("192.168.78.121:1545")
	defer client.Close()
	clusters, err := client.GetClusters(ctx)
	if err != nil {
		t.Fatalf("GetClusters: %v", err)
	}
	t.Logf("кластеров: %d", len(clusters))
	for _, cl := range clusters {
		t.Logf("  %s (%s, host=%s)", cl.Name, cl.UUID, cl.Host)
		ibs, err := client.GetClusterInfobases(ctx, cl.UUID)
		if err != nil {
			t.Fatalf("GetClusterInfobases: %v", err)
		}
		t.Logf("    баз: %d", len(ibs))
		for _, ib := range ibs {
			t.Logf("      %s (%s)", ib.Name, ib.UUID)
		}
	}

	// Провайдер без учётки — полных кандидатов нет (ожидаемо), источник доступен.
	p := &RasProvider{Address: "192.168.78.121:1545"}
	candidates, err := p.Discover(ctx)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	t.Logf("кандидатов без учётки: %d (ожидаемо 0)", len(candidates))
}
