package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
)

// ErrAlreadyQueued — тот же запрос уже ждёт полосы: второй раз в очередь не
// ставим, иначе нетерпеливое нажатие обернулось бы двумя копиями подряд.
var ErrAlreadyQueued = errors.New("уже в очереди")

// OnDemand — задачи по требованию оператора: «снять сейчас» и «проверить
// сейчас» (design-doc §0.1, v1.9).
//
// Обработчик API задачу не исполняет — копия идёт часами. Запрос встаёт в
// полосу задач и ждёт текущую задачу: копия по требованию не делит канал и
// снимки тома с ночным проходом.
//
// Очередь живёт в памяти. Это не намерение: в журнал не пишется, перезапуск
// демона её сбрасывает — оператор увидит, что задачи не было, и нажмёт снова.
type OnDemand struct {
	Scheduler *Scheduler
	Verifier  *Verifier

	// Logf — куда сообщить итог: обработчик API к этому моменту давно ответил.
	Logf func(format string, args ...any)

	ctx      context.Context
	wg       sync.WaitGroup
	mu       sync.Mutex
	backups  map[string]string // источник → номер задачи, пока она в очереди или идёт
	verifies map[string]bool   // точки в очереди на проверку
}

// NewOnDemand — исполнитель, живущий вместе с демоном: остановка ctx
// прерывает идущую задачу и снимает с очереди ждущие.
func NewOnDemand(ctx context.Context, scheduler *Scheduler, verifier *Verifier) *OnDemand {
	return &OnDemand{
		Scheduler: scheduler,
		Verifier:  verifier,
		ctx:       ctx,
		backups:   map[string]string{},
		verifies:  map[string]bool{},
	}
}

// StartBackup ставит копию источника в очередь и сразу возвращает номер
// задачи. Отказ — синхронный и с причиной: источник не под защитой, не в
// статусе OK, задача по нему уже идёт или уже в очереди.
//
// Проверки здесь — для ответа оператору; окончательное слово за полосой:
// RunNow перечитывает источник, когда до него дойдёт очередь, а семафор
// задачи (инв. 22) держит база.
func (o *OnDemand) StartBackup(ctx context.Context, sourceID string) (string, error) {
	src, err := LoadProtectedSource(ctx, o.Scheduler.DB, sourceID)
	if err != nil {
		return "", err
	}
	if src.Status != "OK" {
		return "", fmt.Errorf("%w: статус %s", ErrSourceNotReady, src.Status)
	}
	running, err := runningTask(ctx, o.Scheduler.DB, sourceID)
	if err != nil {
		return "", err
	}
	if running != "" {
		return "", fmt.Errorf("%w (задача %s)", ErrTaskAlreadyRunning, running)
	}

	o.mu.Lock()
	if _, queued := o.backups[sourceID]; queued {
		o.mu.Unlock()
		return "", fmt.Errorf("%w: копия источника %s", ErrAlreadyQueued, sourceID)
	}
	taskID := uuid.NewString()
	o.backups[sourceID] = taskID
	o.wg.Add(1)
	o.mu.Unlock()

	go func() {
		defer o.wg.Done()
		defer o.forgetBackup(sourceID)
		if err := o.Scheduler.RunNow(o.ctx, sourceID, taskID); err != nil {
			o.logf("archikon: копия по требованию, источник %s: %v", sourceID, err)
			return
		}
		o.logf("archikon: копия по требованию снята, источник %s, задача %s", sourceID, taskID)
	}()
	return taskID, nil
}

// StartVerify ставит точку в очередь на проверку.
func (o *OnDemand) StartVerify(ctx context.Context, pointID string) error {
	point, err := LoadPoint(ctx, o.Verifier.DB, pointID)
	if err != nil {
		return err
	}
	if err := verifiable(point); err != nil {
		return err
	}

	o.mu.Lock()
	if o.verifies[pointID] {
		o.mu.Unlock()
		return fmt.Errorf("%w: проверка точки %s", ErrAlreadyQueued, pointID)
	}
	o.verifies[pointID] = true
	o.wg.Add(1)
	o.mu.Unlock()

	go func() {
		defer o.wg.Done()
		defer o.forgetVerify(pointID)
		before, ok, err := o.Verifier.VerifyNow(o.ctx, pointID)
		switch {
		case err != nil:
			o.logf("archikon: проверка по требованию, точка %s: %v", pointID, err)
		case ok:
			o.logf("archikon: точка %s подтверждена", pointID)
		case before.TrustStatus == TrustConfirmed:
			o.logf("archikon: ТОЧКА %s ПЕРЕСТАЛА БЫТЬ ВОССТАНОВИМОЙ", pointID)
		default:
			o.logf("archikon: точка %s проверку не прошла", pointID)
		}
	}()
	return nil
}

// Background запускает работу по требованию вне полосы задач — восстановление
// (v1.12): авария не ждёт ночной копии. Работа живёт столько же, сколько
// демон, и дожидается при остановке (Wait).
func (o *OnDemand) Background(fn func(ctx context.Context)) {
	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		fn(o.ctx)
	}()
}

// QueuedBackups — источники, чья копия по требованию ждёт полосы или идёт.
func (o *OnDemand) QueuedBackups() map[string]string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[string]string, len(o.backups))
	for source, task := range o.backups {
		out[source] = task
	}
	return out
}

// Wait дожидается задач по требованию: при остановке демона базу закрывают
// только после того, как задачи закрыли свои строки (иначе семафор источника
// остался бы занятым до ручной правки).
func (o *OnDemand) Wait() { o.wg.Wait() }

func (o *OnDemand) forgetBackup(sourceID string) {
	o.mu.Lock()
	delete(o.backups, sourceID)
	o.mu.Unlock()
}

func (o *OnDemand) forgetVerify(pointID string) {
	o.mu.Lock()
	delete(o.verifies, pointID)
	o.mu.Unlock()
}

func (o *OnDemand) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

// runningTask — номер идущей задачи источника или пусто.
func runningTask(ctx context.Context, db *sql.DB, sourceID string) (string, error) {
	var id string
	err := db.QueryRowContext(ctx,
		`SELECT id FROM D_BackupTasks WHERE source_ref = ? AND status = 'RUNNING'`, sourceID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("узнать идущую задачу источника %s: %w", sourceID, err)
	}
	return id, nil
}
