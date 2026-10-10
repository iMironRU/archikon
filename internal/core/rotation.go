package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/archikon/archikon/internal/naming"
	"github.com/archikon/archikon/pkg/sdk"
)

// Destinations отдаёт ядру плагин и креды по идентификатору назначения.
// Ротация не знает, что за транспорт под ней (инв. 24).
type Destinations interface {
	For(ctx context.Context, destinationID string) (sdk.StoragePlugin, []byte, error)
}

// RecalculateKeepFlags пересчитывает GFS-флаги точек источника.
//
// Зовётся при закрытии ЗадачиБэкапа. Точки делятся на линии по версии
// политики задачи, снявшей точку (v1.21): линия этой задачи — по схеме и
// поясу из аргументов, прежние линии — по своим, из R_Policies. Смена
// политики не ретроактивна (§5.4): копия новой политики не отнимает слоты у
// старых точек, а лишь двигает окно — старые уходят по своей схеме.
//
// Замороженные (retention_frozen=1) не трогаются: источник списан или линия
// поглощена, новых копий не будет, пересчитывать нечего — точки доживают по
// флагам на момент отрыва (§10.5 мастера).
func RecalculateKeepFlags(
	ctx context.Context, db *sql.DB, sourceRef, policyID string, policyVersion int, gfs GFS, tz string,
) error {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		// TZ политики может не резолвиться на голом контейнере без tzdata.
		// Молча уехать на UTC нельзя — границы суток сдвинутся и ротация
		// оставит не те копии.
		return fmt.Errorf("часовой пояс политики %q: %w", tz, err)
	}

	type line struct {
		gfs    GFS
		loc    *time.Location
		known  bool
		points []Point
	}
	current := fmt.Sprintf("%s\x00%d", policyID, policyVersion)
	lines := map[string]*line{current: {gfs: gfs, loc: loc, known: true}}

	rows, err := db.QueryContext(ctx,
		`SELECT p.id, p.created_at, t.policy_id, t.policy_version,
		        pol.retention_preset, pol.retention_gfs, pol.timezone
		   FROM R_RecoveryPoints p
		   JOIN D_BackupTasks t ON t.id = p.task_ref
		   LEFT JOIN R_Policies pol ON pol.id = t.policy_id AND pol.version = t.policy_version
		  WHERE p.source_ref = ? AND p.artifact_state = 'ALIVE' AND p.retention_frozen = 0
		  ORDER BY p.created_at`, sourceRef)
	if err != nil {
		return fmt.Errorf("прочитать точки источника %s: %w", sourceRef, err)
	}
	defer rows.Close()

	var all []Point
	for rows.Next() {
		var (
			p                 Point
			linePolicy        string
			lineVersion       int
			preset, raw, zone sql.NullString
		)
		if err := rows.Scan(&p.ID, &p.CreatedAt, &linePolicy, &lineVersion, &preset, &raw, &zone); err != nil {
			return fmt.Errorf("разобрать точку: %w", err)
		}
		all = append(all, p)
		key := fmt.Sprintf("%s\x00%d", linePolicy, lineVersion)
		l, ok := lines[key]
		if !ok {
			// Схема прежней версии не читается — линию не трогаем: снять флаги
			// по чужой схеме значило бы вычистить точки, которые ещё нужны.
			l = &line{}
			if g, err := retentionOf(preset.String, raw.String); err == nil && preset.Valid {
				if lz, err := time.LoadLocation(orUTC(zone.String)); err == nil {
					l.gfs, l.loc, l.known = g, lz, true
				}
			}
			lines[key] = l
		}
		l.points = append(l.points, p)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("прочитать точки источника %s: %w", sourceRef, err)
	}

	flags := make(map[string]Keep, len(all))
	for _, l := range lines {
		if !l.known {
			continue
		}
		for id, k := range ComputeLineKeepFlags(l.points, all, l.gfs, l.loc) {
			flags[id] = k
		}
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("начать транзакцию пересчёта: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for id, k := range flags {
		if _, err := tx.ExecContext(ctx,
			`UPDATE R_RecoveryPoints
			    SET is_daily_keep = ?, is_weekly_keep = ?, is_monthly_keep = ?
			  WHERE id = ?`,
			boolToInt(k.Daily), boolToInt(k.Weekly), boolToInt(k.Monthly), id); err != nil {
			return fmt.Errorf("проставить флаги точке %s: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("зафиксировать пересчёт: %w", err)
	}
	return nil
}

// SweepReport — что сделал проход ротации. Годится и для сводки в UI, и для
// инфо-алерта «ротация отработала» (§11.3 мастера).
type SweepReport struct {
	Expired       []string // точки, переведённые жив → истёк
	Deleted       []string // артефакты, снятые с назначения
	KeptImmutable []string // истёкшие логически, но физически живые на WORM
	Failures      map[string]error
}

// Sweep — периодический движок ротации (§5.4 design-doc).
//
// Две фазы, и порядок между ними важен. Сначала точка помечается истёкшей:
// с этого момента каталог перестаёт предлагать её к восстановлению. Только
// потом удаляется артефакт. Обратный порядок означал бы окно, в котором
// витрина обещает восстановимость уже удалённого файла.
//
// Провалившееся удаление не откатывает истечение: артефакт остаётся сиротой,
// следующий проход попробует снова — потому и нужна отметка artifact_removed_at.
func Sweep(ctx context.Context, db *sql.DB, dests Destinations) (SweepReport, error) {
	report := SweepReport{Failures: map[string]error{}}

	// Фаза 0: оторванные точки истекают по календарю своей схемы (v1.25).
	if err := ExpireFrozen(ctx, db, time.Now()); err != nil {
		return report, err
	}

	// Фаза 1: у кого погасли все три флага — тот больше никому не нужен.
	// pinned — ручной вечный архив, под ротацию не попадает (§10.5).
	if _, err := db.ExecContext(ctx,
		`UPDATE R_RecoveryPoints
		    SET artifact_state = 'EXPIRED'
		  WHERE artifact_state = 'ALIVE'
		    AND pinned = 0
		    AND is_daily_keep = 0 AND is_weekly_keep = 0 AND is_monthly_keep = 0`); err != nil {
		return report, fmt.Errorf("пометить истёкшие точки: %w", err)
	}

	// Фаза 2: вычистить артефакты истёкших точек — включая те, у кого прошлый
	// проход упал на delete.
	rows, err := db.QueryContext(ctx,
		`SELECT p.id, p.artifact_key, p.destination_ref
		   FROM R_RecoveryPoints p
		  WHERE p.artifact_state = 'EXPIRED' AND p.artifact_removed_at IS NULL`)
	if err != nil {
		return report, fmt.Errorf("выбрать артефакты к удалению: %w", err)
	}

	type victim struct{ id, key, dest string }
	var victims []victim
	for rows.Next() {
		var v victim
		if err := rows.Scan(&v.id, &v.key, &v.dest); err != nil {
			rows.Close()
			return report, fmt.Errorf("разобрать точку к удалению: %w", err)
		}
		victims = append(victims, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return report, fmt.Errorf("выбрать артефакты к удалению: %w", err)
	}

	for _, v := range victims {
		report.Expired = append(report.Expired, v.id)

		storage, creds, err := dests.For(ctx, v.dest)
		if err != nil {
			report.Failures[v.id] = fmt.Errorf("назначение %s: %w", v.dest, err)
			continue
		}

		// На WORM delete не зовётся вовсе: «истёк» там — чисто логическая
		// отметка каталога, физически объект жив, и восстановиться из него
		// можно (§9.2 мастера). Retention обеспечивает само хранилище.
		if storage.Manifest().IsImmutable {
			report.KeptImmutable = append(report.KeptImmutable, v.id)
			continue
		}

		if err := storage.Delete(ctx, v.key, creds); err != nil {
			report.Failures[v.id] = fmt.Errorf("удалить артефакт %s: %w", v.key, err)
			continue
		}
		// Спутник уходит следом. Он писался последним — пусть удаляется первым
		// по смыслу: без него точка и так неполна.
		if err := storage.Delete(ctx, naming.MetaKey(v.key), creds); err != nil {
			report.Failures[v.id] = fmt.Errorf("удалить meta.yml для %s: %w", v.key, err)
			continue
		}

		if _, err := db.ExecContext(ctx,
			`UPDATE R_RecoveryPoints SET artifact_removed_at = CURRENT_TIMESTAMP WHERE id = ?`,
			v.id); err != nil {
			return report, fmt.Errorf("отметить удаление артефакта точки %s: %w", v.id, err)
		}
		report.Deleted = append(report.Deleted, v.id)
	}

	return report, nil
}

// ExpireFrozen снимает флаги с замороженных незакреплённых точек, чей
// календарный срок наступил (мастер §10.5, v1.25). Пересчёта слотов у них
// нет — новых копий не будет, — поэтому «штатно истекают» значит: слот
// выпал из окна через N дней / недель / месяцев от своего начала, по схеме и
// в поясе версии политики, снявшей точку (та же оценка «хранится до», что
// показывает каталог). Схема или пояс не читаются — точку не трогаем.
func ExpireFrozen(ctx context.Context, db *sql.DB, now time.Time) error {
	rows, err := db.QueryContext(ctx,
		`SELECT p.id, p.created_at, p.is_daily_keep, p.is_weekly_keep, p.is_monthly_keep,
		        pol.retention_preset, pol.retention_gfs, pol.timezone
		   FROM R_RecoveryPoints p
		   JOIN D_BackupTasks t ON t.id = p.task_ref
		   LEFT JOIN R_Policies pol ON pol.id = t.policy_id AND pol.version = t.policy_version
		  WHERE p.artifact_state = 'ALIVE' AND p.retention_frozen = 1 AND p.pinned = 0
		    AND (p.is_daily_keep = 1 OR p.is_weekly_keep = 1 OR p.is_monthly_keep = 1)`)
	if err != nil {
		return fmt.Errorf("выбрать замороженные точки: %w", err)
	}
	var due []string
	for rows.Next() {
		var (
			id                string
			created           time.Time
			d, w, m           int
			preset, raw, zone sql.NullString
		)
		if err := rows.Scan(&id, &created, &d, &w, &m, &preset, &raw, &zone); err != nil {
			rows.Close()
			return fmt.Errorf("разобрать замороженную точку: %w", err)
		}
		if !preset.Valid {
			continue
		}
		gfs, err := retentionOf(preset.String, raw.String)
		if err != nil {
			continue
		}
		loc, err := time.LoadLocation(orUTC(zone.String))
		if err != nil {
			continue
		}
		until, ok := EstimateKeepUntil(created, Keep{Daily: d == 1, Weekly: w == 1, Monthly: m == 1}, gfs, loc)
		if ok && !now.Before(until) {
			due = append(due, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("выбрать замороженные точки: %w", err)
	}
	for _, id := range due {
		if _, err := db.ExecContext(ctx,
			`UPDATE R_RecoveryPoints SET is_daily_keep = 0, is_weekly_keep = 0, is_monthly_keep = 0
			  WHERE id = ? AND pinned = 0`, id); err != nil {
			return fmt.Errorf("снять флаги замороженной точки %s: %w", id, err)
		}
	}
	return nil
}

// AlertRotationDeleteFailed — ротация не смогла удалить файл копии: место не
// освобождается, чинить (v1.28).
const AlertRotationDeleteFailed = "ROTATION_DELETE_FAILED"

// rotationSummaryNames — сколько баз перечислять в сводке ротации.
const rotationSummaryNames = 10

// RaiseRotationAlerts — алерты прохода ротации (мастер §11.3–11.4, v1.28).
//
// Сводка «Ротация отработала» (инфо) — одна в сутки и только если с прошлой
// сводки удалялись файлы копий: штатное истечение — сводкой, не по каждой
// копии. Сбой удаления — отдельный операционный алерт раз в сутки на
// хранилище: место не освобождается; само удаление повторяется на каждом
// проходе (artifact_removed_at остаётся пустым).
func RaiseRotationAlerts(ctx context.Context, db *sql.DB, report SweepReport, now time.Time) error {
	var recent int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM D_Alerts WHERE alert_type = ? AND created_at > datetime('now','-1 day')`,
		AlertRotationDone).Scan(&recent); err != nil {
		return fmt.Errorf("найти прошлую сводку ротации: %w", err)
	}
	if recent == 0 {
		const since = `COALESCE((SELECT MAX(created_at) FROM D_Alerts WHERE alert_type = 'ROTATION_DONE'),
		                        datetime('now','-1 day'))`
		var removed, freed int64
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(SUM(artifact_size), 0) FROM R_RecoveryPoints
			  WHERE artifact_removed_at > `+since).Scan(&removed, &freed); err != nil {
			return fmt.Errorf("посчитать удалённые копии: %w", err)
		}
		if removed > 0 {
			rows, err := db.QueryContext(ctx,
				`SELECT DISTINCT COALESCE(s.name, p.source_ref) FROM R_RecoveryPoints p
				   LEFT JOIN R_Sources s ON s.native_id = p.source_ref
				  WHERE p.artifact_removed_at > `+since+` ORDER BY 1`)
			if err != nil {
				return fmt.Errorf("перечислить базы сводки ротации: %w", err)
			}
			var names []string
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					rows.Close()
					return fmt.Errorf("разобрать базу сводки ротации: %w", err)
				}
				names = append(names, name)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("перечислить базы сводки ротации: %w", err)
			}
			shown := names
			if len(shown) > rotationSummaryNames {
				shown = shown[:rotationSummaryNames]
			}
			if err := Raise(ctx, db, Alert{
				Class:    sdk.ClassInfo,
				Type:     AlertRotationDone,
				Severity: sdk.SeverityLow,
				Payload:  map[string]any{"удалено": removed, "освобождено": freed, "базы": shown, "баз": len(names)},
			}); err != nil {
				return err
			}
		}
	}

	if len(report.Failures) == 0 {
		return nil
	}
	type failed struct {
		name, reason string
		count        int
	}
	byDest := map[string]*failed{}
	var order []string
	for pointID, ferr := range report.Failures {
		var dest, name string
		if err := db.QueryRowContext(ctx,
			`SELECT p.destination_ref, COALESCE(d.name, p.destination_ref) FROM R_RecoveryPoints p
			   LEFT JOIN R_Destinations d ON d.id = p.destination_ref WHERE p.id = ?`, pointID).Scan(&dest, &name); err != nil {
			continue
		}
		f, ok := byDest[dest]
		if !ok {
			f = &failed{name: name, reason: ferr.Error()}
			byDest[dest] = f
			order = append(order, dest)
		}
		f.count++
	}
	for _, dest := range order {
		f := byDest[dest]
		if err := RaiseDailyBy(ctx, db, Alert{
			Class:    sdk.ClassOperational,
			Type:     AlertRotationDeleteFailed,
			Severity: sdk.SeverityMedium,
			Payload:  map[string]any{"destination_id": dest, "хранилище": f.name, "не_удалено": f.count, "reason": f.reason},
		}, "destination_id", dest, now); err != nil {
			return err
		}
	}
	return nil
}

// ErrDestinationUnknown — назначение не зарегистрировано в реестре плагинов.
var ErrDestinationUnknown = errors.New("назначение неизвестно")

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
