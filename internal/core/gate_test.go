package core

import (
	"context"
	"testing"
	"time"
)

// Полоса пускает столько, сколько разрешено пределом политики (v1.45).
func TestGateRespectsCapacity(t *testing.T) {
	g := NewGate()
	rel1, err := g.Acquire(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	rel2, err := g.Acquire(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := g.Used(); got != 2 {
		t.Fatalf("занято %d из 2", got)
	}

	// Третье место при пределе 2 не выдаётся: ждём, пока не освободят.
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if _, err := g.Acquire(ctx, 2); err == nil {
		t.Fatal("выдано третье место при пределе 2")
	}

	rel1()
	if got := g.Used(); got != 1 {
		t.Fatalf("после освобождения занято %d", got)
	}
	rel2()
	rel2() // повторное освобождение не должно уводить счётчик в минус
	if got := g.Used(); got != 0 {
		t.Fatalf("счётчик после освобождения %d", got)
	}
}

// Предел 1 ведёт себя как прежняя одиночная полоса.
func TestGateCapacityOneSerializes(t *testing.T) {
	g := NewGate()
	rel, err := g.Acquire(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if _, err := g.Acquire(ctx, 1); err == nil {
		t.Fatal("второе место при пределе 1")
	}
	rel()
}

// Ноль и выход за границу не блокируют копии навсегда.
func TestCapacityOf(t *testing.T) {
	cases := map[int]int{0: 1, -3: 1, 1: 1, 3: 3, 9: 4}
	for in, want := range cases {
		if got := capacityOf(ProtectedSource{MaxParallel: in}); got != want {
			t.Errorf("предел %d → %d, ожидалось %d", in, got, want)
		}
	}
}
