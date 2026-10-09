package main

import (
	"context"
	"database/sql"
	"log"
	"os"
	"time"

	"github.com/archikon/archikon/internal/core"
)

// notifyEvery — как часто демон разносит алерты по каналам (v1.26).
const notifyEvery = 30 * time.Second

// notifyLoop доставляет алерты в каналы уведомлений до остановки демона.
func notifyLoop(ctx context.Context, db *sql.DB, n core.Notifiers) {
	host, _ := os.Hostname()
	ticker := time.NewTicker(notifyEvery)
	defer ticker.Stop()
	for {
		rep, err := core.DispatchNotifications(ctx, db, n, host)
		switch {
		case err != nil && ctx.Err() == nil:
			log.Printf("archikon: доставка уведомлений: %v", err)
		case rep.Sent+rep.Failed > 0:
			log.Printf("archikon: уведомления — отправлено %d, ждут повтора %d, не доставлено %d", rep.Sent, rep.Retried, rep.Failed)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
