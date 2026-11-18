package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/archikon/archikon/internal/api"
	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/scan"
	"github.com/archikon/archikon/pkg/sdk"
)

// scanRunner периодически ищет базы и распознаёт их природу (§6.3).
//
// Настройка — намерение InstanceSetting «scan» (v1.24), правится на экране
// «Где искать базы». Пока её не сохраняли — переменные окружения службы:
//
//	ARCHIKON_SCAN_EVERY    период (например 15m); по умолчанию 15m, 0 — выключить
//	ARCHIKON_SCAN_DIRS     каталоги обхода за *.1CD, через ';'
//	ARCHIKON_SCAN_SRVINFO  '1' — стандартные пути srvinfo; иначе список через ';'
//	ARCHIKON_SCAN_V8I      '1' — читать клиентские списки ibases.v8i
//
// Настройка перечитывается на каждом проходе: перезапуск службы не нужен.
type scanRunner struct {
	db   *sql.DB
	keys *crypto.Keyring // кластерные пароли ras (ScopeRas); nil — только summary
	env  *intent.ScanSetting
	now  func() time.Time
	// prober — чтение конфигурации файловых баз через archikon-1cdinfo.
	// nil — помощника нет, поля конфигурации останутся пустыми.
	prober *scan.ConfigProber

	// wake — «искать сейчас» (v1.24): будит цикл демона, не дожидаясь тика.
	wake chan struct{}

	mu       sync.Mutex
	last     time.Time
	force    bool
	running  bool
	lastErr  string
	found    *api.ScanSummary
	failures map[string]string
}

const defaultScanEvery = 15 * time.Minute

func newScanRunner(db *sql.DB, keys *crypto.Keyring) *scanRunner {
	return &scanRunner{db: db, keys: keys, env: scanFromEnv(), now: time.Now,
		wake: make(chan struct{}, 1), prober: &scan.ConfigProber{}}
}

// scanFromEnv — настройка из ARCHIKON_SCAN_*; nil, если не задано ничего.
func scanFromEnv() *intent.ScanSetting {
	every := os.Getenv("ARCHIKON_SCAN_EVERY")
	dirs := splitList(os.Getenv("ARCHIKON_SCAN_DIRS"))
	srvinfo := os.Getenv("ARCHIKON_SCAN_SRVINFO")
	v8i := os.Getenv("ARCHIKON_SCAN_V8I") == "1"
	if every == "" && len(dirs) == 0 && srvinfo == "" && !v8i {
		return nil
	}
	s := &intent.ScanSetting{Every: every, Dirs: dirs, V8i: v8i}
	if every != "" && every != "0" {
		if d, err := time.ParseDuration(every); err != nil || d <= 0 {
			log.Printf("archikon: не разобрал ARCHIKON_SCAN_EVERY=%q, беру 15m", every)
			s.Every = ""
		}
	}
	if srvinfo != "" {
		s.SrvInfo = true
		if srvinfo != "1" {
			s.SrvInfoPaths = splitList(srvinfo)
		}
	}
	return s
}

// scanPlan — настройка, разложенная для прохода.
type scanPlan struct {
	setting   intent.ScanSetting
	source    string // setting | env | none
	every     time.Duration
	providers []scan.Provider
	kinds     map[string]bool // типы, которые сканируем (для пометки пропавших)
	fileRoots []string
	view      []api.ScanProvider
}

func (p scanPlan) enabled() bool { return p.every > 0 && len(p.providers) > 0 }

// plan — действующая настройка: сохранённая в журнале главнее окружения.
func (r *scanRunner) plan(ctx context.Context) scanPlan {
	p := scanPlan{source: "none"}
	var raw string
	err := r.db.QueryRowContext(ctx,
		`SELECT value FROM R_InstanceSettings WHERE key = ?`, intent.SettingScan).Scan(&raw)
	switch {
	case err == nil:
		if jerr := json.Unmarshal([]byte(raw), &p.setting); jerr != nil {
			log.Printf("archikon: не разобрал настройку поиска баз: %v", jerr)
		} else {
			p.source = "setting"
		}
	case errors.Is(err, sql.ErrNoRows):
	default:
		log.Printf("archikon: не прочитал настройку поиска баз: %v", err)
	}
	if p.source == "none" && r.env != nil {
		p.setting, p.source = *r.env, "env"
	}

	switch p.setting.Every {
	case "0":
	case "":
		p.every = defaultScanEvery
	default:
		if d, err := time.ParseDuration(p.setting.Every); err == nil && d > 0 {
			p.every = d
		} else {
			p.every = defaultScanEvery
		}
	}

	p.kinds = map[string]bool{}
	s := p.setting
	if len(s.Dirs) > 0 {
		p.providers = append(p.providers, &scan.FileWalkProvider{Roots: s.Dirs})
		p.kinds[scan.KindFile] = true
		p.fileRoots = s.Dirs
		p.view = append(p.view, api.ScanProvider{Kind: "dirs", Paths: s.Dirs})
	}
	if s.SrvInfo {
		p.providers = append(p.providers, &scan.SrvInfoProvider{Roots: s.SrvInfoPaths})
		p.kinds[scan.KindClientServer] = true
		p.view = append(p.view, api.ScanProvider{Kind: "srvinfo", Paths: s.SrvInfoPaths, Default: len(s.SrvInfoPaths) == 0})
	}
	if s.V8i {
		// v8i приносит и файловые, и клиент-серверные — но как подсказку.
		// Для пометки пропавших ненадёжен, типы отсюда в kinds не добавляем.
		p.providers = append(p.providers, &scan.V8iProvider{})
		p.view = append(p.view, api.ScanProvider{Kind: "v8i", Default: true})
	}
	for _, ras := range s.Ras {
		if ras.Address == "" {
			continue
		}
		provider := &scan.RasProvider{Address: ras.Address, ClusterUser: ras.User}
		// Пароль кластера — из keyring (ScopeRas), не из настройки. Без него
		// ras отдаёт только краткий список (имя+uuid) — кандидатов не будет.
		if r.keys != nil {
			if raw, err := r.keys.Secret(ctx, crypto.ScopeRas, ras.Address); err == nil {
				provider.ClusterPassword = string(raw)
			}
		}
		p.providers = append(p.providers, provider)
		p.kinds[scan.KindClientServer] = true
		p.view = append(p.view, api.ScanProvider{Kind: "ras", Paths: []string{ras.Address}})
	}
	return p
}

// RunNow — «искать сейчас» (v1.24): проход на ближайшем витке цикла демона.
func (r *scanRunner) RunNow(ctx context.Context) error {
	if !r.plan(ctx).enabled() {
		return api.ErrScanOff
	}
	r.mu.Lock()
	r.force = true
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default: // уже разбужен
	}
	return nil
}

func (r *scanRunner) maybeRun(ctx context.Context) {
	p := r.plan(ctx)
	r.mu.Lock()
	due := p.enabled() && (r.force || r.last.IsZero() || r.now().Sub(r.last) >= p.every)
	if due {
		r.last, r.force, r.running = r.now(), false, true
	}
	r.mu.Unlock()
	if !due {
		return
	}
	defer func() {
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
	}()

	report, err := scan.CycleWith(ctx, r.db, r.prober, p.providers...)
	if err != nil {
		log.Printf("archikon: скан прерван: %v", err)
		r.remember(nil, err.Error(), nil)
		return
	}

	// Сбой поставщика — не пустота парка, а слепое пятно: сообщаем громко.
	failures := map[string]string{}
	kinds := map[string]bool{}
	for k, v := range p.kinds {
		kinds[k] = v
	}
	for name, e := range report.Failures {
		log.Printf("archikon: поставщик %s не отработал: %v", name, e)
		failures[name] = e.Error()
		// Не прочитанный реестр — не «базы исчезли» (v1.24): этот тип в
		// проходе не помечаем пропавшим, иначе копии всех его баз встали бы.
		switch {
		case strings.HasPrefix(name, scan.ProviderSrvInfo):
			delete(kinds, scan.KindClientServer)
		case strings.HasPrefix(name, scan.ProviderRas):
			delete(kinds, scan.KindClientServer)
		case strings.HasPrefix(name, scan.ProviderFileWalk):
			delete(kinds, scan.KindFile)
		}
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

	// Новая база, ещё не под защитой (v1.x): не пропустить — оператор должен
	// взять её под защиту, пока свежая (решение 18.11.2026, issue №11).
	for _, o := range report.Outcomes {
		if o.Outcome != scan.OutcomeNew {
			continue
		}
		if err := core.RaiseOnce(ctx, r.db, core.Alert{
			Class:    sdk.ClassOperational,
			Type:     core.AlertScanNewBase,
			Severity: sdk.SeverityMedium,
			SourceID: o.SourceID,
			Payload:  map[string]any{"база": o.Candidate.Name},
		}, 24*time.Hour); err != nil {
			log.Printf("archikon: алерт о новой базе %s не записан: %v", o.Candidate.Name, err)
		}
	}

	missing, err := scan.MarkMissing(ctx, r.db, report, kinds, p.fileRoots)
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

// Status — настройка сканера и последний проход (v1.13, настройка — v1.24).
func (r *scanRunner) Status(ctx context.Context) api.ScanStatus {
	p := r.plan(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg := p.setting
	if cfg.Every == "" {
		cfg.Every = fmtEvery(defaultScanEvery)
	}
	st := api.ScanStatus{
		Enabled:         p.enabled(),
		Source:          p.source,
		Providers:       append([]api.ScanProvider{}, p.view...),
		Config:          cfg,
		SrvInfoDefaults: scan.DefaultSrvInfoRoots,
		Running:         r.running || r.force,
		LastError:       r.lastErr,
		LastFound:       r.found,
		Failures:        r.failures,
	}
	if p.every > 0 {
		st.Every = fmtEvery(p.every)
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
