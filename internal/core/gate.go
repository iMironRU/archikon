package core

import (
	"context"
	"sync"
	"time"
)

// Gate — полоса задач, которая пускает не одну, а до предела политики (v1.45).
//
// Раньше полосой был sync.Mutex: строго одна копия в мире. Это безопасно, но
// делало бессмысленным любой предел параллельности, а полный набор из сотни
// гигабайт уезжал в хранилище только за счёт длинной ночи. Теперь полоса
// считает идущие задачи и пускает столько, сколько разрешено политикой
// источника; правило «один экземпляр СУБД — одна копия» проверяется отдельно,
// до входа в полосу (scheduler.canStart).
type Gate struct {
	mu   sync.Mutex
	used int
}

// NewGate — пустая полоса.
func NewGate() *Gate { return &Gate{} }

// Used — сколько задач держат полосу (для отчётов и тестов).
func (g *Gate) Used() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.used
}

// Acquire занимает место в полосе, ожидая, пока не освободится.
//
// capacity — предел политики источника: 1 значит «по одной», как было раньше.
// Ожидание прерывается отменой контекста: остановка демона не должна ждать
// освобождения полосы.
func (g *Gate) Acquire(ctx context.Context, capacity int) (func(), error) {
	if capacity < 1 {
		capacity = 1
	}
	for {
		g.mu.Lock()
		if g.used < capacity {
			g.used++
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					g.used--
					g.mu.Unlock()
				})
			}, nil
		}
		g.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
			// Опрос вместо condition variable: освобождение приходит из другой
			// горутины, а ждать нужно с отменой контекста. 200 мс для задач,
			// которые идут минутами, — шум.
		}
	}
}

// capacityOf — предел параллельности источника: политика могла прийти и нулём
// (старые записи), и выходом за границу (правилось вручную в базе).
func capacityOf(src ProtectedSource) int {
	switch {
	case src.MaxParallel <= 0:
		return 1
	case src.MaxParallel > 4:
		return 4
	default:
		return src.MaxParallel
	}
}
