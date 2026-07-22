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
// Зовётся один раз при закрытии ЗадачиБэкапа — по версии политики этой задачи.
// Замороженные (retention_frozen=1) не трогаются: источник списан или линия
// поглощена, новых копий не будет, пересчитывать нечего — точки доживают по
// флагам на момент отрыва (§10.5 мастера).
func RecalculateKeepFlags(
	ctx context.Context, db *sql.DB, sourceRef string, gfs GFS, tz string,
) error {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		// TZ политики может не резолвиться на голом контейнере без tzdata.
		// Молча уехать на UTC нельзя — границы суток сдвинутся и ротация
		// оставит не те копии.
		return fmt.Errorf("часовой пояс политики %q: %w", tz, err)
	}

	rows, err := db.QueryContext(ctx,
		`SELECT id, created_at FROM R_RecoveryPoints
		  WHERE source_ref = ? AND artifact_state = 'ALIVE' AND retention_frozen = 0
		  ORDER BY created_at`, sourceRef)
	if err != nil {
		return fmt.Errorf("прочитать точки источника %s: %w", sourceRef, err)
	}
	defer rows.Close()

	var points []Point
	for rows.Next() {
		var p Point
		if err := rows.Scan(&p.ID, &p.CreatedAt); err != nil {
			return fmt.Errorf("разобрать точку: %w", err)
		}
		points = append(points, p)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("прочитать точки источника %s: %w", sourceRef, err)
	}

	flags := ComputeKeepFlags(points, gfs, loc)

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

// ErrDestinationUnknown — назначение не зарегистрировано в реестре плагинов.
var ErrDestinationUnknown = errors.New("назначение неизвестно")

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
