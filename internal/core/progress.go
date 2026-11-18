package core

import (
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Фазы хода задачи (v1.12). Каждая — либо с байтами (сделано из всего), либо
// без них, когда работу делает внешняя система и мерить нечем.
const (
	PhaseCopy    = "copy"    // копия: стратегия пишет поток прямо в хранилище
	PhaseProduce = "produce" // копия: СУБД пишет файл в staging, байтов не видно
	PhaseUpload  = "upload"  // копия: снятый файл уходит в хранилище
	PhaseFetch   = "fetch"   // восстановление: копия читается из хранилища в файл
	PhaseApply   = "apply"   // восстановление: СУБД применяет файл, байтов не видно
	PhaseRestore = "restore" // восстановление потоком: чтение и применение разом
)

// Progress — ход идущих задач копирования и восстановления (v1.12).
//
// Живёт в памяти, а не в базе: это наблюдение за процессом, а не факт. После
// перезапуска демона задачи закрываются (SweepInterrupted), и их ход теряет
// смысл вместе с ними.
type Progress struct {
	mu      sync.Mutex
	entries map[string]*Meter
}

// NewProgress — пустой реестр хода.
func NewProgress() *Progress {
	return &Progress{entries: map[string]*Meter{}}
}

// Start заводит счётчик задачи. У пустого реестра — пустой счётчик: его
// методы ничего не делают, и задаче не нужно проверять, ведётся ли учёт.
func (p *Progress) Start(id string) *Meter {
	if p == nil {
		return nil
	}
	m := &Meter{started: time.Now()}
	p.mu.Lock()
	p.entries[id] = m
	p.mu.Unlock()
	return m
}

// Finish убирает счётчик закончившейся задачи: её итог — в документе.
func (p *Progress) Finish(id string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.entries, id)
	p.mu.Unlock()
}

// Get — ход задачи, если она идёт.
func (p *Progress) Get(id string) (ProgressSnapshot, bool) {
	if p == nil {
		return ProgressSnapshot{}, false
	}
	p.mu.Lock()
	m, ok := p.entries[id]
	p.mu.Unlock()
	if !ok {
		return ProgressSnapshot{}, false
	}
	return m.Snapshot(), true
}

// Meter — счётчик одной задачи. Методы безопасны для nil и для вызова из
// разных горутин: байты считает поток данных, а читает их API.
type Meter struct {
	started time.Time

	mu           sync.Mutex
	phase        string
	phaseStarted time.Time

	done  atomic.Int64
	total atomic.Int64
}

// Phase начинает фазу: сделанное обнуляется, всего — оценка или 0 (неизвестно).
func (m *Meter) Phase(name string, total int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.phase, m.phaseStarted = name, time.Now()
	m.mu.Unlock()
	m.done.Store(0)
	m.total.Store(max(total, 0))
}

// Add учитывает переданные байты.
func (m *Meter) Add(n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.done.Add(n)
}

// Writer — w, считающий то, что через него прошло.
func (m *Meter) Writer(w io.Writer) io.Writer {
	if m == nil {
		return w
	}
	return meterWriter{w: w, m: m}
}

// Reader — r, считающий прочитанное.
func (m *Meter) Reader(r io.Reader) io.Reader {
	if m == nil {
		return r
	}
	return meterReader{r: r, m: m}
}

type meterWriter struct {
	w io.Writer
	m *Meter
}

func (mw meterWriter) Write(p []byte) (int, error) {
	n, err := mw.w.Write(p)
	mw.m.Add(int64(n))
	return n, err
}

type meterReader struct {
	r io.Reader
	m *Meter
}

func (mr meterReader) Read(p []byte) (int, error) {
	n, err := mr.r.Read(p)
	mr.m.Add(int64(n))
	return n, err
}

// Snapshot — ход на сейчас.
func (m *Meter) Snapshot() ProgressSnapshot {
	if m == nil {
		return ProgressSnapshot{}
	}
	m.mu.Lock()
	phase, phaseStarted := m.phase, m.phaseStarted
	m.mu.Unlock()
	return ProgressSnapshot{
		Phase:          phase,
		Done:           m.done.Load(),
		Total:          m.total.Load(),
		StartedAt:      m.started,
		PhaseStartedAt: phaseStarted,
	}
}

// ProgressSnapshot — ход задачи на момент чтения.
type ProgressSnapshot struct {
	Phase          string
	Done, Total    int64
	StartedAt      time.Time
	PhaseStartedAt time.Time
}

// Percent — доля сделанного в текущей фазе. Пока задача идёт, не больше 99:
// оценка объёма — оценка, и «100 %» при ещё идущей задаче было бы враньём.
func (s ProgressSnapshot) Percent() (int, bool) {
	if s.Total <= 0 {
		return 0, false
	}
	return int(min(s.Done*100/s.Total, 99)), true
}

// Speed — средняя скорость текущей фазы (байт/с) с её начала. Нужна, чтобы
// оператор видел, насколько забит канал при загрузке копии в назначение.
func (s ProgressSnapshot) Speed(now time.Time) (int64, bool) {
	if s.Done <= 0 || s.PhaseStartedAt.IsZero() {
		return 0, false
	}
	elapsed := now.Sub(s.PhaseStartedAt)
	if elapsed <= 0 {
		return 0, false
	}
	return int64(float64(s.Done) / elapsed.Seconds()), true
}

// ETA — сколько примерно осталось в текущей фазе: прошедшее время фазы,
// растянутое на несделанную часть. Нет оценки объёма или сделано меньше
// процента — оценки нет: в начале фазы через поток идут единицы байт
// (заголовок шифрования, пока СУБД ещё пишет файл), и линейная оценка дала бы
// недели (проверено вживую на MS SQL).
func (s ProgressSnapshot) ETA(now time.Time) (time.Duration, bool) {
	if s.Total <= 0 || s.Done <= 0 || s.PhaseStartedAt.IsZero() {
		return 0, false
	}
	if s.Done < max(s.Total/100, 1) {
		return 0, false
	}
	left := s.Total - s.Done
	if left <= 0 {
		return 0, true
	}
	elapsed := now.Sub(s.PhaseStartedAt)
	return time.Duration(float64(elapsed) * float64(left) / float64(s.Done)), true
}
