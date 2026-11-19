package core

import (
	"fmt"
	"testing"
	"time"
)

// Решение по GFS зафиксировано тестом (v1.46): окна календарные (день, неделя с
// понедельника по ISO, месяц с 1-го числа), представитель слота — самая поздняя
// копия слота. Именно это и надо было записать: при разборе «почему удалилось
// именно это» ответ должен быть проверяемым, а не «так исторически вышло».
func TestGFSWindowsAreCalendar(t *testing.T) {
	loc := time.UTC
	// 2026-11-02 — понедельник.
	mon := time.Date(2026, 11, 2, 3, 0, 0, 0, loc)
	sun := mon.AddDate(0, 0, 6)
	nextMon := mon.AddDate(0, 0, 7)

	if weekSlot(mon, loc) != weekSlot(sun, loc) {
		t.Fatalf("понедельник и воскресенье одной недели попали в разные слоты: %s / %s",
			weekSlot(mon, loc), weekSlot(sun, loc))
	}
	if weekSlot(mon, loc) == weekSlot(nextMon, loc) {
		t.Fatalf("соседние недели в одном слоте: %s", weekSlot(mon, loc))
	}
	if monthSlot(time.Date(2026, 11, 1, 0, 5, 0, 0, loc), loc) != monthSlot(time.Date(2026, 11, 30, 23, 55, 0, 0, loc), loc) {
		t.Fatal("1 и 30 ноября попали в разные месячные слоты")
	}
	if monthSlot(time.Date(2026, 11, 30, 23, 0, 0, 0, loc), loc) == monthSlot(time.Date(2026, 12, 1, 1, 0, 0, 0, loc), loc) {
		t.Fatal("ноябрь и декабрь в одном месячном слоте")
	}
}

// Пятьсот дней ежедневных копий при схеме 7/4/6: живых точек 14–16, и каждая —
// последняя копия своего слота (v1.46).
func TestGFSFiveHundredDays(t *testing.T) {
	loc := time.UTC
	gfs := GFS{Daily: 7, Weekly: 4, Monthly: 6}
	start := time.Date(2025, 1, 1, 3, 0, 0, 0, loc)

	var points []Point
	for i := 0; i < 500; i++ {
		at := start.AddDate(0, 0, i)
		points = append(points, Point{ID: at.Format("2006-01-02"), CreatedAt: at})
	}
	flags := ComputeKeepFlags(points, gfs, loc)

	kept := map[string]bool{}
	for id, k := range flags {
		if k.Any() {
			kept[id] = true
		}
	}
	// 7 дневных + 4 недельных + 6 месячных слотов, минус пересечения: недельный
	// и месячный представители часто совпадают с дневными.
	if len(kept) < 14 || len(kept) > 16 {
		t.Fatalf("живых точек %d, ожидалось 14–16 при 7/4/6", len(kept))
	}

	// Каждая живая точка — последняя в своём слоте: следующая за ней копия
	// того же дня/недели/месяца существует и флага не получила.
	bySlot := map[string]time.Time{}
	for _, p := range points {
		for _, key := range []string{"d:" + daySlot(p.CreatedAt, loc), "w:" + weekSlot(p.CreatedAt, loc), "m:" + monthSlot(p.CreatedAt, loc)} {
			if at, ok := bySlot[key]; !ok || p.CreatedAt.After(at) {
				bySlot[key] = p.CreatedAt
			}
		}
	}
	for id := range kept {
		var at time.Time
		for _, p := range points {
			if p.ID == id {
				at = p.CreatedAt
			}
		}
		if at.IsZero() {
			t.Fatalf("живая точка %s не найдена в истории", id)
		}
		isRep := bySlot["d:"+daySlot(at, loc)].Equal(at) ||
			bySlot["w:"+weekSlot(at, loc)].Equal(at) ||
			bySlot["m:"+monthSlot(at, loc)].Equal(at)
		if !isRep {
			t.Fatalf("точка %s жива, но не последняя ни в одном слоте (%s)", id, at.Format(time.RFC3339))
		}
	}

	// Самая свежая копия жива всегда: иначе терять нечего.
	if !kept[points[len(points)-1].ID] {
		t.Fatal("последняя снятая копия не попала в хранение")
	}
	// Самая старая — уже нет.
	if kept[points[0].ID] {
		t.Fatal("копия 500-дневной давности всё ещё в окне хранения")
	}
	fmt.Printf("живых точек при 7/4/6 за 500 дней: %d\n", len(kept))
}
