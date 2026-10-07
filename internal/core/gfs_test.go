package core

import (
	"fmt"
	"testing"
	"time"
)

func at(day int, hour int) time.Time {
	return time.Date(2026, 7, day, hour, 0, 0, 0, time.UTC)
}

func points(times ...time.Time) []Point {
	out := make([]Point, len(times))
	for i, t := range times {
		out[i] = Point{ID: fmt.Sprintf("pt-%02d", i), CreatedAt: t}
	}
	return out
}

func TestDailyWindowKeepsFreshest(t *testing.T) {
	// Пять суток подряд, окно — три дня.
	pts := points(at(10, 3), at(11, 3), at(12, 3), at(13, 3), at(14, 3))
	flags := ComputeKeepFlags(pts, GFS{Daily: 3}, time.UTC)

	for i, p := range pts {
		want := i >= 2
		if got := flags[p.ID].Daily; got != want {
			t.Fatalf("точка %s (%s): daily=%v, ожидалось %v", p.ID, p.CreatedAt.Format("01-02"), got, want)
		}
	}
}

// Несколько копий за день: слот занимает последняя, ручной прогон в обед
// не должен вытеснять ночную из окна отдельным слотом.
func TestSeveralPerDayCollapseToOneSlot(t *testing.T) {
	pts := points(at(10, 3), at(10, 14), at(11, 3))
	flags := ComputeKeepFlags(pts, GFS{Daily: 2}, time.UTC)

	if flags["pt-00"].Daily {
		t.Fatal("ранняя копия дня заняла слот вместо последней")
	}
	if !flags["pt-01"].Daily || !flags["pt-02"].Daily {
		t.Fatalf("оба дневных слота должны быть заняты: %+v", flags)
	}
}

func TestWeeklyAndMonthlySlots(t *testing.T) {
	// Июнь и июль 2026: копии раз в неделю.
	pts := []Point{
		{ID: "июнь-1", CreatedAt: time.Date(2026, 6, 1, 3, 0, 0, 0, time.UTC)},
		{ID: "июнь-2", CreatedAt: time.Date(2026, 6, 8, 3, 0, 0, 0, time.UTC)},
		{ID: "июнь-3", CreatedAt: time.Date(2026, 6, 29, 3, 0, 0, 0, time.UTC)},
		{ID: "июль-1", CreatedAt: time.Date(2026, 7, 6, 3, 0, 0, 0, time.UTC)},
		{ID: "июль-2", CreatedAt: time.Date(2026, 7, 13, 3, 0, 0, 0, time.UTC)},
	}
	flags := ComputeKeepFlags(pts, GFS{Daily: 1, Weekly: 2, Monthly: 2}, time.UTC)

	if !flags["июль-2"].Weekly || !flags["июль-1"].Weekly {
		t.Fatalf("две последние недели не удержаны: %+v", flags)
	}
	if flags["июнь-2"].Weekly {
		t.Fatal("неделя за окном удержана")
	}
	// Месячные слоты: последняя копия июня и последняя июля.
	if !flags["июнь-3"].Monthly || !flags["июль-2"].Monthly {
		t.Fatalf("месячные слоты заняты не теми копиями: %+v", flags)
	}
	if flags["июнь-1"].Monthly || flags["июнь-2"].Monthly {
		t.Fatal("месячный слот занят не последней копией месяца")
	}
}

// Точка, у которой погасли все три флага, — кандидат на истечение.
func TestAllFlagsDownMeansExpirable(t *testing.T) {
	pts := points(at(1, 3), at(2, 3), at(3, 3))
	flags := ComputeKeepFlags(pts, GFS{Daily: 1}, time.UTC)

	if flags["pt-02"].Any() != true {
		t.Fatal("самая свежая копия должна удерживаться")
	}
	if flags["pt-00"].Any() || flags["pt-01"].Any() {
		t.Fatalf("вытесненные копии всё ещё удерживаются: %+v", flags)
	}
}

// Границы суток считаются в TZ политики: ночная копия по Екатеринбургу
// в UTC приходится на предыдущие сутки.
func TestSlotsUseePolicyTimezone(t *testing.T) {
	ekb, err := time.LoadLocation("Asia/Yekaterinburg")
	if err != nil {
		t.Skipf("нет tzdata: %v", err)
	}
	// 03:00 и 23:00 по Екатеринбургу 14 июля — одни сутки локально,
	// но 22:00 13-го и 18:00 14-го по UTC.
	pts := []Point{
		{ID: "ночь", CreatedAt: time.Date(2026, 7, 14, 3, 0, 0, 0, ekb)},
		{ID: "вечер", CreatedAt: time.Date(2026, 7, 14, 23, 0, 0, 0, ekb)},
	}

	local := ComputeKeepFlags(pts, GFS{Daily: 1}, ekb)
	if local["ночь"].Daily || !local["вечер"].Daily {
		t.Fatalf("в TZ политики это один слот, удержать надо последнюю: %+v", local)
	}

	utc := ComputeKeepFlags(pts, GFS{Daily: 1}, time.UTC)
	if utc["ночь"].Daily {
		t.Fatalf("в UTC копии попадают в разные сутки — проверка потеряла смысл: %+v", utc)
	}
}

// Окно считается в копиях, а не в календаре: «12 месячных» — это двенадцать
// последних месячных копий, даже если между ними были простои. Иначе после
// перерыва в защите старые копии посыпались бы разом.
func TestWindowCountsSlotsNotCalendar(t *testing.T) {
	pts := []Point{
		{ID: "позапрошлый-год", CreatedAt: time.Date(2024, 1, 5, 3, 0, 0, 0, time.UTC)},
		{ID: "свежая", CreatedAt: time.Date(2026, 7, 14, 3, 0, 0, 0, time.UTC)},
	}
	flags := ComputeKeepFlags(pts, GFS{Monthly: 12}, time.UTC)

	if !flags["позапрошлый-год"].Monthly {
		t.Fatal("копия выпала из окна по календарю, хотя месячных копий всего две")
	}
}

func TestZeroWindowKeepsNothing(t *testing.T) {
	pts := points(at(10, 3), at(11, 3))
	flags := ComputeKeepFlags(pts, GFS{}, time.UTC)
	for id, k := range flags {
		if k.Any() {
			t.Fatalf("при пустой схеме удержана точка %s", id)
		}
	}
}

func TestPresetByName(t *testing.T) {
	if got, err := PresetByName("GFS_CLASSIC"); err != nil || got != PresetGFS {
		t.Fatalf("GFS_CLASSIC = %+v (%v)", got, err)
	}
	if _, err := PresetByName("СВОЯ"); err == nil {
		t.Fatal("неизвестный пресет принят")
	}
}

// «Хранится до» — оценка по самому долгому флагу от начала слота (v1.13).
func TestEstimateKeepUntil(t *testing.T) {
	loc := time.FixedZone("MSK", 3*3600)
	created := time.Date(2026, 10, 7, 3, 2, 0, 0, loc) // среда
	gfs := GFS{Daily: 7, Weekly: 4, Monthly: 12}

	cases := []struct {
		name string
		keep Keep
		want time.Time
		ok   bool
	}{
		{"дневная", Keep{Daily: true}, time.Date(2026, 10, 14, 0, 0, 0, 0, loc), true},
		{"недельная — от понедельника", Keep{Daily: true, Weekly: true}, time.Date(2026, 11, 2, 0, 0, 0, 0, loc), true},
		{"месячная — от первого числа", Keep{Weekly: true, Monthly: true}, time.Date(2027, 10, 1, 0, 0, 0, 0, loc), true},
		{"без флагов — уйдёт на ротации", Keep{}, time.Time{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := EstimateKeepUntil(created, c.keep, gfs, loc)
			if ok != c.ok || !got.Equal(c.want) {
				t.Fatalf("оценка %s (%v), ожидалось %s (%v)", got, ok, c.want, c.ok)
			}
		})
	}
}
