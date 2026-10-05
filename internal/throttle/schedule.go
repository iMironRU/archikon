package throttle

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MinBitsPerSecond — нижняя граница осмысленного ограничения. Меньше 64 Кбит/с
// копия базы не доедет никогда: почти наверняка перепутаны единицы (байты
// вместо бит, «10» вместо «10 Мбит/с»).
const MinBitsPerSecond = 64_000

// Schedule — расписание скорости назначения (design-doc §0.1, v1.7).
//
// Окна проверяются по порядку, срабатывает первое подходящее; вне окон
// действует обычное ограничение назначения (throttle_bps). Окно с bps = 0 —
// «в это время без ограничения».
type Schedule struct {
	Timezone string   `json:"timezone"`
	Windows  []Window `json:"windows"`

	loc *time.Location
}

// Window — окно расписания. Days — дни недели по ISO (1 — понедельник,
// 7 — воскресенье); пусто — каждый день. From/To — «ЧЧ:ММ», To может быть
// «24:00». From > To — окно через полночь: вечер дня из Days и утро
// следующего за ним дня.
type Window struct {
	Days []int  `json:"days,omitempty"`
	From string `json:"from"`
	To   string `json:"to"`
	BPS  int64  `json:"bps"`

	from, to int // минуты от начала суток
}

// maxWindows — защита от вставки бессмыслицы: расписание читается на каждом
// куске потока.
const maxWindows = 32

// ParseSchedule разбирает и проверяет расписание. Пустое — nil без ошибки.
func ParseSchedule(raw []byte) (*Schedule, error) {
	if len(strings.TrimSpace(string(raw))) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s Schedule
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("разобрать расписание скорости: %w", err)
	}
	if err := s.prepare(); err != nil {
		return nil, err
	}
	if len(s.Windows) == 0 {
		return nil, nil
	}
	return &s, nil
}

func (s *Schedule) prepare() error {
	if s.Timezone == "" {
		s.Timezone = "Local"
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return fmt.Errorf("часовой пояс расписания %q: %w", s.Timezone, err)
	}
	s.loc = loc
	if len(s.Windows) > maxWindows {
		return fmt.Errorf("в расписании %d окон — больше %d не бывает осмысленно", len(s.Windows), maxWindows)
	}
	for i := range s.Windows {
		w := &s.Windows[i]
		if w.from, err = parseClock(w.From, false); err != nil {
			return fmt.Errorf("окно %d: начало: %w", i+1, err)
		}
		if w.to, err = parseClock(w.To, true); err != nil {
			return fmt.Errorf("окно %d: конец: %w", i+1, err)
		}
		if w.from == w.to {
			return fmt.Errorf("окно %d: начало и конец совпадают (%s) — окно пустое", i+1, w.From)
		}
		for _, d := range w.Days {
			if d < 1 || d > 7 {
				return fmt.Errorf("окно %d: день недели %d — нужен 1 (пн) … 7 (вс)", i+1, d)
			}
		}
		if w.BPS < 0 || (w.BPS > 0 && w.BPS < MinBitsPerSecond) {
			return fmt.Errorf("окно %d: ограничение %d бит/с — нужен 0 (без ограничения) или не меньше 64 Кбит/с", i+1, w.BPS)
		}
	}
	return nil
}

// parseClock — «ЧЧ:ММ» в минуты от начала суток; «24:00» — только как конец.
func parseClock(s string, end bool) (int, error) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return 0, fmt.Errorf("%q — нужен формат ЧЧ:ММ", s)
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || mm < 0 || mm > 59 || hh < 0 || hh > 24 || (hh == 24 && (mm != 0 || !end)) {
		return 0, fmt.Errorf("%q — нужен формат ЧЧ:ММ", s)
	}
	return hh*60 + mm, nil
}

// lookup — какое окно действует в момент t (по часовому поясу расписания).
func (s *Schedule) lookup(t time.Time) (Window, bool) {
	local := t.In(s.loc)
	minute := local.Hour()*60 + local.Minute()
	today := isoWeekday(local.Weekday())
	yesterday := today - 1
	if yesterday == 0 {
		yesterday = 7
	}
	for _, w := range s.Windows {
		if w.from < w.to {
			if minute >= w.from && minute < w.to && w.hasDay(today) {
				return w, true
			}
			continue
		}
		// Через полночь: вечерняя часть — в день из списка, утренняя — на
		// следующий день после дня из списка.
		if minute >= w.from && w.hasDay(today) {
			return w, true
		}
		if minute < w.to && w.hasDay(yesterday) {
			return w, true
		}
	}
	return Window{}, false
}

func (w Window) hasDay(day int) bool {
	if len(w.Days) == 0 {
		return true
	}
	for _, d := range w.Days {
		if d == day {
			return true
		}
	}
	return false
}

func isoWeekday(d time.Weekday) int {
	if d == time.Sunday {
		return 7
	}
	return int(d)
}

// Settings — скорость назначения целиком: обычное ограничение и расписание.
type Settings struct {
	DefaultBPS int64
	Schedule   *Schedule
}

// BitsAt — действующее ограничение в момент t, бит/с; 0 — без ограничения.
func (s Settings) BitsAt(t time.Time) int64 {
	if s.Schedule != nil {
		if w, ok := s.Schedule.lookup(t); ok {
			return w.BPS
		}
	}
	return s.DefaultBPS
}

// Limited — бывает ли ограничение хоть когда-нибудь. Нет — назначение не
// оборачивается вовсе.
func (s Settings) Limited() bool {
	if s.DefaultBPS > 0 {
		return true
	}
	if s.Schedule != nil {
		for _, w := range s.Schedule.Windows {
			if w.BPS > 0 {
				return true
			}
		}
	}
	return false
}

// ErrNegative — отрицательное ограничение.
var ErrNegative = errors.New("ограничение скорости не может быть отрицательным")

// CheckBits проверяет обычное ограничение назначения: 0 — без ограничения.
func CheckBits(bps int64) error {
	switch {
	case bps < 0:
		return ErrNegative
	case bps > 0 && bps < MinBitsPerSecond:
		return fmt.Errorf("ограничение %d бит/с меньше 64 Кбит/с — проверьте единицы (throttle_bps — биты в секунду)", bps)
	}
	return nil
}
