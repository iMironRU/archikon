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

// readinessLoop — самопроверка защищаемых баз (мастер §11.6, v1.18): сможет
// ли Архикон снять копию, — сразу после старта и дальше раз в every. Своя
// горутина: probe ходит в СУБД и может ждать таймаута. Ноль — выключена.
func readinessLoop(ctx context.Context, m *core.ReadinessMonitor, every time.Duration) {
	if every <= 0 {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		reports, err := m.Pass(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("archikon: самопроверка прервана: %v", err)
		}
		for _, r := range reports {
			if !r.OK() {
				log.Printf("archikon: копию источника %s снять не получится: %v", r.SourceID, r.Reasons)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
