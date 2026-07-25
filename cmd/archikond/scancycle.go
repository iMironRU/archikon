package main

import (
	"context"
	"database/sql"
	"log"
	"os"
	"strings"
	"time"

	"github.com/archikon/archikon/internal/scan"
)

// scanRunner периодически ищет базы и распознаёт их природу (§6.3).
//
// Настройка — переменными окружения (пути обычно машинно-зависимы, в аргументах
// им тесно):
//
//	ARCHIKON_SCAN_EVERY    период (например 15m); по умолчанию 15m, 0 — выключить
//	ARCHIKON_SCAN_DIRS     каталоги обхода за *.1CD, через ';'
//	ARCHIKON_SCAN_SRVINFO  '1' — стандартные пути srvinfo; иначе список через ';'
//	ARCHIKON_SCAN_V8I      '1' — читать клиентские списки ibases.v8i
type scanRunner struct {
	db        *sql.DB
	providers []scan.Provider
	kinds     map[string]bool // типы, которые реально сканируем (для пометки пропавших)
	every     time.Duration
	last      time.Time
	now       func() time.Time
}

func newScanRunner(db *sql.DB) *scanRunner {
	runner := &scanRunner{db: db, kinds: map[string]bool{}, every: 15 * time.Minute, now: time.Now}

	if raw := os.Getenv("ARCHIKON_SCAN_EVERY"); raw != "" {
		if every, err := time.ParseDuration(raw); err == nil {
			runner.every = every
		} else {
			log.Printf("archikon: не разобрал ARCHIKON_SCAN_EVERY=%q, беру 15m", raw)
		}
	}

	if dirs := splitList(os.Getenv("ARCHIKON_SCAN_DIRS")); len(dirs) > 0 {
		runner.providers = append(runner.providers, &scan.FileWalkProvider{Roots: dirs})
		runner.kinds[scan.KindFile] = true
	}
	if srvinfo := os.Getenv("ARCHIKON_SCAN_SRVINFO"); srvinfo != "" {
		provider := &scan.SrvInfoProvider{}
		if srvinfo != "1" {
			provider.Roots = splitList(srvinfo)
		}
		runner.providers = append(runner.providers, provider)
		runner.kinds[scan.KindClientServer] = true
	}
	if os.Getenv("ARCHIKON_SCAN_V8I") == "1" {
		// v8i приносит и файловые, и клиент-серверные — но как подсказку.
		// Для пометки пропавших ненадёжен, типы отсюда в kinds не добавляем.
		runner.providers = append(runner.providers, &scan.V8iProvider{})
	}
	return runner
}

func (r *scanRunner) enabled() bool { return r.every > 0 && len(r.providers) > 0 }

func (r *scanRunner) maybeRun(ctx context.Context) {
	if !r.enabled() {
		return
	}
	if !r.last.IsZero() && r.now().Sub(r.last) < r.every {
		return
	}
	r.last = r.now()

	report, err := scan.Cycle(ctx, r.db, r.providers...)
	if err != nil {
		log.Printf("archikon: скан прерван: %v", err)
		return
	}

	// Сбой поставщика — не пустота парка, а слепое пятно: сообщаем громко.
	for name, e := range report.Failures {
		log.Printf("archikon: поставщик %s не отработал: %v", name, e)
	}
	summarize(report)

	missing, err := scan.MarkMissing(ctx, r.db, report, r.kinds)
	if err != nil {
		log.Printf("archikon: пометка пропавших: %v", err)
		return
	}
	if len(missing) > 0 {
		log.Printf("archikon: пропали источники (переведены в LOST): %d", len(missing))
	}
}

func summarize(report scan.CycleReport) {
	var news, copies, moves, overwrites, questions int
	for _, o := range report.Outcomes {
		switch o.Outcome {
		case scan.OutcomeNew:
			news++
		case scan.OutcomeCopy:
			copies++
		case scan.OutcomeMoved:
			moves++
		case scan.OutcomeOverwrite:
			overwrites++
		case scan.OutcomeNeedsAnswer:
			questions++
		}
	}
	if news+copies+moves+overwrites+questions > 0 {
		log.Printf("archikon: скан — новых %d, копий %d, переездов %d, перезаписей %d, вопросов %d",
			news, copies, moves, overwrites, questions)
	}
}

func splitList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ";") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
