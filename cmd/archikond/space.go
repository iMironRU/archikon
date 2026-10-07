package main

import (
	"context"
	"log"
	"time"

	"github.com/archikon/archikon/internal/core"
)

// spaceLoop — фоновый замер места в хранилищах с порогом (мастер §10.6,
// v1.13). Своя горутина: у S3 с квотой замер — перебор объектов, главный цикл
// его ждать не должен. Нулевой период — замер выключен.
func spaceLoop(ctx context.Context, m *core.SpaceMonitor, every time.Duration) {
	if every <= 0 {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		reports, err := m.Pass(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("archikon: замер места прерван: %v", err)
		}
		for _, r := range reports {
			if r.Err != "" {
				log.Printf("archikon: хранилище %s недоступно: %s", r.DestinationID, r.Err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
