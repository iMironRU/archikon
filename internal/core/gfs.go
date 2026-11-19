package core

import (
	"fmt"
	"sort"
	"time"
)

// GFS — схема хранения из версии политики (мастер §10.3).
type GFS struct {
	Daily   int `json:"daily"`
	Weekly  int `json:"weekly"`
	Monthly int `json:"monthly"`
}

// Пресеты retention.
var (
	PresetSimple = GFS{Daily: 7}
	PresetGFS    = GFS{Daily: 7, Weekly: 4, Monthly: 12}
	PresetLong   = GFS{Daily: 14, Weekly: 8, Monthly: 24}
)

// PresetByName возвращает схему по имени из политики.
func PresetByName(name string) (GFS, error) {
	switch name {
	case "SIMPLE":
		return PresetSimple, nil
	case "GFS_CLASSIC":
		return PresetGFS, nil
	case "LONG":
		return PresetLong, nil
	default:
		return GFS{}, fmt.Errorf("неизвестный пресет retention %q", name)
	}
}

// Point — то, что движку ротации нужно знать о точке. Цепочек нет, поэтому
// решение принимается по одной копии независимо от остальных (инв. 3).
type Point struct {
	ID        string
	CreatedAt time.Time
}

// Keep — денормализованные флаги слотов. Проставляются один раз при закрытии
// задачи по версии политики этой задачи и дальше живут своей жизнью: смена
// версии политики не ретроактивна (§5.4 design-doc).
type Keep struct {
	Daily   bool
	Weekly  bool
	Monthly bool
}

// Any — точка ещё нужна хотя бы одному слоту.
func (k Keep) Any() bool { return k.Daily || k.Weekly || k.Monthly }

// ComputeKeepFlags раскладывает копии по слотам и решает, какие ещё нужны.
//
// Правило (§10.4 мастера): последняя копия дня/недели/месяца в окне хранения
// получает соответствующий флаг; вытесненные за окно флаг теряют. Точка, у
// которой погасли все три, — кандидат на истечение.
//
// Границы слотов — календарные, в TZ политики.
// TODO(открытый вопрос, мастер §15): календарные vs скользящие окна.
func ComputeKeepFlags(points []Point, gfs GFS, loc *time.Location) map[string]Keep {
	return ComputeLineKeepFlags(points, points, gfs, loc)
}

// ComputeLineKeepFlags — флаги линии точек одной версии политики (v1.21).
//
// Представитель слота — последняя копия линии в нём: копия другой политики
// его не вытесняет, иначе смена политики отнимала бы у старых точек слоты
// (§5.4: существующие доживают по своим флагам). Окно — N самых свежих
// слотов, где есть копии базы любой линии (all): старые точки уходят, когда
// новых копий наберётся на окно их схемы, а без новых копий не уходят вовсе.
func ComputeLineKeepFlags(line, all []Point, gfs GFS, loc *time.Location) map[string]Keep {
	if loc == nil {
		loc = time.UTC
	}
	flags := make(map[string]Keep, len(line))
	for _, p := range line {
		flags[p.ID] = Keep{}
	}

	markSlots(line, all, flags, gfs.Daily, loc, daySlot, func(k *Keep) { k.Daily = true })
	markSlots(line, all, flags, gfs.Weekly, loc, weekSlot, func(k *Keep) { k.Weekly = true })
	markSlots(line, all, flags, gfs.Monthly, loc, monthSlot, func(k *Keep) { k.Monthly = true })

	return flags
}

// markSlots оставляет по одной копии линии на слот — последнюю — и отмечает
// тех, чей слот среди window самых свежих слотов базы.
func markSlots(
	line, all []Point,
	flags map[string]Keep,
	window int,
	loc *time.Location,
	slotOf func(time.Time, *time.Location) string,
	set func(*Keep),
) {
	if window <= 0 {
		return
	}

	// Последняя копия слота. При нескольких за день это самая свежая:
	// она ближе всего к состоянию на конец слота.
	// TODO(открытый вопрос, мастер §15): «последняя копия слота» при нескольких за день.
	last := make(map[string]Point)
	for _, p := range line {
		slot := slotOf(p.CreatedAt, loc)
		if prev, ok := last[slot]; !ok || p.CreatedAt.After(prev.CreatedAt) {
			last[slot] = p
		}
	}

	seen := make(map[string]bool)
	slots := make([]string, 0, len(all))
	for _, p := range all {
		if slot := slotOf(p.CreatedAt, loc); !seen[slot] {
			seen[slot] = true
			slots = append(slots, slot)
		}
	}
	// Ключи слотов лексикографически возрастают вместе со временем,
	// поэтому обратная сортировка даёт «самые свежие сверху».
	sort.Sort(sort.Reverse(sort.StringSlice(slots)))

	for i, slot := range slots {
		if i >= window {
			break
		}
		p, ok := last[slot]
		if !ok {
			continue // слот занят копиями другой линии
		}
		k := flags[p.ID]
		set(&k)
		flags[p.ID] = k
	}
}

func daySlot(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02")
}

func weekSlot(t time.Time, loc *time.Location) string {
	year, week := t.In(loc).ISOWeek()
	return fmt.Sprintf("%04d-W%02d", year, week)
}

func monthSlot(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01")
}

// EstimateKeepUntil — до какого момента точка, скорее всего, проживёт (v1.13).
//
// Это оценка, а не обещание: окно хранения — N последних слотов, в которых
// есть копии, а не N дней от сегодня. При регулярных копиях слот точки
// выпадет из окна через N дней / недель / месяцев от своего начала. Берётся
// самый долгий из флагов точки. Флагов нет — точка уйдёт на ближайшей
// ротации, оценки нет.
func EstimateKeepUntil(created time.Time, keep Keep, gfs GFS, loc *time.Location) (time.Time, bool) {
	if loc == nil {
		loc = time.UTC
	}
	t := created.In(loc)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)

	var until time.Time
	later := func(c time.Time) {
		if c.After(until) {
			until = c
		}
	}
	if keep.Daily && gfs.Daily > 0 {
		later(day.AddDate(0, 0, gfs.Daily))
	}
	if keep.Weekly && gfs.Weekly > 0 {
		// Слот недели — ISO-неделя, с понедельника.
		monday := day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
		later(monday.AddDate(0, 0, 7*gfs.Weekly))
	}
	if keep.Monthly && gfs.Monthly > 0 {
		first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc)
		later(first.AddDate(0, gfs.Monthly, 0))
	}
	return until, !until.IsZero()
}

// KeepReason — почему точка ещё хранится, словами оператора (v1.46).
//
// Нужно для разбора «почему удалилось именно это» и «почему это ещё лежит»:
// флаги слотов отвечают на вопрос «в каком окне», а не «почему». Пустая строка —
// точка ничего не держит и является кандидатом на истечение.
func KeepReason(k Keep, pinned, frozen bool) string {
	if pinned {
		return "закреплена вручную: не удаляется до снятия закрепления"
	}
	if frozen {
		return "оставлена при снятии источника или слиянии: доживает по своим флагам"
	}
	var slots []string
	if k.Daily {
		slots = append(slots, "дня")
	}
	if k.Weekly {
		slots = append(slots, "недели")
	}
	if k.Monthly {
		slots = append(slots, "месяца")
	}
	switch len(slots) {
	case 0:
		return ""
	case 1:
		return "последняя копия " + slots[0] + " в окне хранения"
	default:
		return "последняя копия " + joinRu(slots) + " в окне хранения"
	}
}

// joinRu — «дня, недели и месяца»: перечисление по-русски, без Оксфордской запятой.
func joinRu(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	case 2:
		return parts[0] + " и " + parts[1]
	default:
		out := ""
		for i, p := range parts {
			switch i {
			case 0:
				out = p
			case len(parts) - 1:
				out += " и " + p
			default:
				out += ", " + p
			}
		}
		return out
	}
}
