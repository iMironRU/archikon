package throttle

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"
)

func mustSchedule(t *testing.T, raw string) *Schedule {
	t.Helper()
	s, err := ParseSchedule([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ekb — момент по екатеринбургскому времени (UTC+5, без перехода на летнее).
func ekb(t *testing.T, value string) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Yekaterinburg")
	if err != nil {
		t.Fatal(err)
	}
	at, err := time.ParseInLocation("2006-01-02 15:04", value, loc)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// Днём в будни канал нужен людям, ночью и в выходные — копиям.
func TestScheduleWorkdayWindow(t *testing.T) {
	s := Settings{DefaultBPS: 0, Schedule: mustSchedule(t, `{"timezone":"Asia/Yekaterinburg",
		"windows":[{"days":[1,2,3,4,5],"from":"08:00","to":"20:00","bps":10000000}]}`)}

	cases := map[string]int64{
		"2026-10-05 07:59": 0,        // понедельник, до окна
		"2026-10-05 08:00": 10000000, // начало включено
		"2026-10-05 19:59": 10000000,
		"2026-10-05 20:00": 0, // конец не включён
		"2026-10-10 12:00": 0, // суббота
	}
	for at, want := range cases {
		if got := s.BitsAt(ekb(t, at)); got != want {
			t.Fatalf("%s: %d бит/с, ожидалось %d", at, got, want)
		}
	}
}

// Окно через полночь: вечер дня из списка и утро следующего за ним дня.
func TestScheduleOvernightWindow(t *testing.T) {
	// По пятницам с 22:00 до 06:00 — в пике ночных выгрузок 1С канал занят.
	s := Settings{DefaultBPS: 50_000_000, Schedule: mustSchedule(t, `{"timezone":"Asia/Yekaterinburg",
		"windows":[{"days":[5],"from":"22:00","to":"06:00","bps":5000000}]}`)}
	cases := map[string]int64{
		"2026-10-09 21:59": 50_000_000, // пятница, ещё не окно
		"2026-10-09 23:00": 5_000_000,  // пятница вечер
		"2026-10-10 05:59": 5_000_000,  // утро субботы — хвост пятничного окна
		"2026-10-10 06:00": 50_000_000,
		"2026-10-10 23:00": 50_000_000, // суббота вечер — суббота не в списке
		"2026-10-05 03:00": 50_000_000, // утро понедельника — воскресенья в списке нет
	}
	for at, want := range cases {
		if got := s.BitsAt(ekb(t, at)); got != want {
			t.Fatalf("%s: %d бит/с, ожидалось %d", at, got, want)
		}
	}
}

// Срабатывает первое подходящее окно; окно с 0 — «в это время без ограничения».
func TestScheduleFirstMatchWinsAndZeroLifts(t *testing.T) {
	s := Settings{DefaultBPS: 20_000_000, Schedule: mustSchedule(t, `{"timezone":"Asia/Yekaterinburg","windows":[
		{"from":"00:00","to":"06:00","bps":0},
		{"from":"00:00","to":"24:00","bps":8000000}]}`)}
	if got := s.BitsAt(ekb(t, "2026-10-05 03:00")); got != 0 {
		t.Fatalf("ночью ограничение %d, ожидалось снятие", got)
	}
	if got := s.BitsAt(ekb(t, "2026-10-05 12:00")); got != 8_000_000 {
		t.Fatalf("днём %d", got)
	}
	if !s.Limited() {
		t.Fatal("расписание с ограничением не признано ограничением")
	}
}

// Часовой пояс расписания, а не сервера: 08:00 по Москве — это 10:00 по
// Екатеринбургу.
func TestScheduleUsesItsTimezone(t *testing.T) {
	s := Settings{Schedule: mustSchedule(t, `{"timezone":"Europe/Moscow",
		"windows":[{"from":"08:00","to":"09:00","bps":1000000}]}`)}
	if got := s.BitsAt(ekb(t, "2026-10-05 10:30")); got != 1_000_000 {
		t.Fatalf("10:30 по Екатеринбургу (08:30 по Москве): %d", got)
	}
	if got := s.BitsAt(ekb(t, "2026-10-05 08:30")); got != 0 {
		t.Fatalf("08:30 по Екатеринбургу (06:30 по Москве): %d", got)
	}
}

func TestScheduleRejectsNonsense(t *testing.T) {
	bad := map[string]string{
		"нет пояса":        `{"timezone":"Марс/Олимп","windows":[{"from":"08:00","to":"09:00","bps":1000000}]}`,
		"не время":         `{"windows":[{"from":"8 утра","to":"09:00","bps":1000000}]}`,
		"25 часов":         `{"windows":[{"from":"08:00","to":"25:00","bps":1000000}]}`,
		"24:00 в начале":   `{"windows":[{"from":"24:00","to":"09:00","bps":1000000}]}`,
		"пустое окно":      `{"windows":[{"from":"08:00","to":"08:00","bps":1000000}]}`,
		"восьмой день":     `{"windows":[{"days":[8],"from":"08:00","to":"09:00","bps":1000000}]}`,
		"байты вместо бит": `{"windows":[{"from":"08:00","to":"09:00","bps":1000}]}`,
		"отрицательное":    `{"windows":[{"from":"08:00","to":"09:00","bps":-1}]}`,
	}
	for name, raw := range bad {
		if _, err := ParseSchedule([]byte(raw)); err == nil {
			t.Fatalf("%s: расписание принято", name)
		}
	}
	if s, err := ParseSchedule([]byte(`{"timezone":"Asia/Yekaterinburg","windows":[]}`)); err != nil || s != nil {
		t.Fatalf("расписание без окон — это отсутствие расписания: %v %v", s, err)
	}
}

// Главное свойство: окно меняется посреди долгой заливки — и скорость с ним.
// 6 МБ: первые ~2 МБ при 1 МБ/с до 20:00, остальное после 20:00 без ограничения.
func TestRateChangesMidTransfer(t *testing.T) {
	sched := Settings{Schedule: mustSchedule(t, `{"timezone":"Asia/Yekaterinburg",
		"windows":[{"from":"08:00","to":"20:00","bps":8000000}]}`)}
	l := FromSettings(sched)
	now := ekb(t, "2026-10-05 19:59").Add(58 * time.Second) // за 2 секунды до конца окна
	var slept time.Duration
	l.now = func() time.Time { return now }
	l.sleep = func(_ context.Context, d time.Duration) error {
		slept += d
		now = now.Add(d)
		return nil
	}

	n, err := io.Copy(io.Discard, l.Reader(context.Background(), bytes.NewReader(make([]byte, 6<<20))))
	if err != nil || n != 6<<20 {
		t.Fatalf("прочитано %d (%v)", n, err)
	}
	// Без смены окна 6 МБ при 1 МБ/с заняли бы ~6 секунд; с ней — около двух.
	if slept < 1800*time.Millisecond || slept > 2300*time.Millisecond {
		t.Fatalf("ограничение ждало %s — окно не сменилось посреди заливки", slept)
	}
}

func TestCheckBits(t *testing.T) {
	for _, ok := range []int64{0, MinBitsPerSecond, 100_000_000} {
		if err := CheckBits(ok); err != nil {
			t.Fatalf("%d: %v", ok, err)
		}
	}
	for _, bad := range []int64{-1, 1000} {
		if err := CheckBits(bad); err == nil {
			t.Fatalf("%d принято", bad)
		}
	}
}
