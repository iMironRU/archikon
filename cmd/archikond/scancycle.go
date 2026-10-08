package main

import (
	"context"
	"database/sql"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/archikon/archikon/internal/api"
	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/scan"
	"github.com/archikon/archikon/pkg/sdk"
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
//
// Экран настроек показывает настройку и последний проход только для чтения
// (Status, v1.13).
type scanRunner struct {
	db        *sql.DB
	providers []scan.Provider
	kinds     map[string]bool // типы, которые реально сканируем (для пометки пропавших)
	every     time.Duration
	last      time.Time
	now       func() time.Time

	// config — то же, что providers, словами для экрана настроек.
	config []api.ScanProvider

	mu       sync.Mutex
	lastErr  string
	found    *api.ScanSummary
	failures map[string]string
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
		runner.config = append(runner.config, api.ScanProvider{Kind: "dirs", Paths: dirs})
	}
	if srvinfo := os.Getenv("ARCHIKON_SCAN_SRVINFO"); srvinfo != "" {
		provider := &scan.SrvInfoProvider{}
		view := api.ScanProvider{Kind: "srvinfo", Default: true}
		if srvinfo != "1" {
			provider.Roots = splitList(srvinfo)
			view = api.ScanProvider{Kind: "srvinfo", Paths: provider.Roots}
		}
		runner.providers = append(runner.providers, provider)
		runner.kinds[scan.KindClientServer] = true
		runner.config = append(runner.config, view)
	}
	if os.Getenv("ARCHIKON_SCAN_V8I") == "1" {
		// v8i приносит и файловые, и клиент-серверные — но как подсказку.
		// Для пометки пропавших ненадёжен, типы отсюда в kinds не добавляем.
		runner.providers = append(runner.providers, &scan.V8iProvider{})
		runner.config = append(runner.config, api.ScanProvider{Kind: "v8i", Default: true})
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
	r.mu.Lock()
	r.last = r.now()
	r.mu.Unlock()

	report, err := scan.Cycle(ctx, r.db, r.providers...)
	if err != nil {
		log.Printf("archikon: скан прерван: %v", err)
		r.remember(nil, err.Error(), nil)
		return
	}

	// Сбой поставщика — не пустота парка, а слепое пятно: сообщаем громко.
	failures := map[string]string{}
	for name, e := range report.Failures {
		log.Printf("archikon: поставщик %s не отработал: %v", name, e)
		failures[name] = e.Error()
		// Не только в «Настройки → Где искать базы», но и алертом раз в
		// сутки на поставщика: там базы перестали быть видны (v1.18).
		if err := core.RaiseDailyBy(ctx, r.db, core.Alert{
			Class:    sdk.ClassOperational,
			Type:     core.AlertScanSourceFailed,
			Severity: sdk.SeverityMedium,
			Payload:  map[string]any{"provider": name, "reason": e.Error()},
		}, "provider", name, time.Now()); err != nil {
			log.Printf("archikon: алерт о сканере не записан: %v", err)
		}
	}
	found := summarize(report)

	missing, err := scan.MarkMissing(ctx, r.db, report, r.kinds)
	if err != nil {
		log.Printf("archikon: пометка пропавших: %v", err)
		r.remember(&found, "пометка пропавших: "+err.Error(), failures)
		return
	}
	if len(missing) > 0 {
		log.Printf("archikon: пропали источники (переведены в LOST): %d", len(missing))
	}
	found.Missing = len(missing)
	r.remember(&found, "", failures)
}

func (r *scanRunner) remember(found *api.ScanSummary, errText string, failures map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.found, r.lastErr, r.failures = found, errText, failures
}

// Status — настройка сканера и последний проход (v1.13).
func (r *scanRunner) Status() api.ScanStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := api.ScanStatus{
		Enabled:   r.enabled(),
		Source:    "env",
		Providers: append([]api.ScanProvider{}, r.config...),
		LastError: r.lastErr,
		LastFound: r.found,
		Failures:  r.failures,
	}
	if r.every > 0 {
		st.Every = fmtEvery(r.every)
	}
	if !r.last.IsZero() {
		at := r.last.UTC()
		st.LastRunAt = &at
	}
	return st
}

func summarize(report scan.CycleReport) api.ScanSummary {
	found := api.ScanSummary{Seen: len(report.Outcomes)}
	for _, o := range report.Outcomes {
		switch o.Outcome {
		case scan.OutcomeNew:
			found.New++
		case scan.OutcomeCopy:
			found.Copies++
		case scan.OutcomeMoved:
			found.Moves++
		case scan.OutcomeOverwrite:
			found.Overwrites++
		case scan.OutcomeNeedsAnswer:
			found.Questions++
		}
	}
	if found.New+found.Copies+found.Moves+found.Overwrites+found.Questions > 0 {
		log.Printf("archikon: скан — новых %d, копий %d, переездов %d, перезаписей %d, вопросов %d",
			found.New, found.Copies, found.Moves, found.Overwrites, found.Questions)
	}
	return found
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
