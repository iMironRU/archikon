package scan

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
)

// Cycle — один проход обнаружения: собрать кандидатов поставщиками и провести
// каждого через дерево распознавания (§6.3).
//
// Родословную от СУБД (family_guid) здесь не читаем: на момент обнаружения база
// ещё не под защитой, кред бэкапа нет, и подключаться нечем. Клиент-серверная
// MSSQL-база регистрируется без family_guid — как самореферентная; родословную
// записывает первая задача бэкапа, у которой creds уже есть (core.confirmLineage). Следствие:
// копию MSSQL-базы до первого бэкапа оригинала дерево может не распознать.
// TODO(§6.3): дочитывать family_guid оппортунистически, когда creds доступны.
type CycleReport struct {
	// Outcomes — что дерево решило по каждому найденному кандидату.
	Outcomes []IngestResult
	// Failures — поставщики, которые не отработали (по имени). Пустой инвентарь
	// от сбоя поставщика не должен выглядеть как «баз нет» (§6.3).
	Failures map[string]error
	// IngestErrors — кандидаты, на которых споткнулось само распознавание.
	IngestErrors map[string]error
}

// Cycle прогоняет поставщиков и распознаёт найденное.
//
// Ошибка на одном кандидате не отменяет остальных: одна нечитаемая база не
// повод оставить весь парк незамеченным.
func Cycle(ctx context.Context, db *sql.DB, providers ...Provider) (CycleReport, error) {
	return CycleWith(ctx, db, nil, providers...)
}

// CycleWith — тот же проход, но с чтением конфигурации файловых баз.
//
// prober == nil — конфигурацию не читаем (например, помощника нет в поставке):
// скан работает как раньше, поля остаются пустыми.
func CycleWith(ctx context.Context, db *sql.DB, prober *ConfigProber, providers ...Provider) (CycleReport, error) {
	report := CycleReport{
		Failures:     map[string]error{},
		IngestErrors: map[string]error{},
	}

	candidates, failures := Scan(ctx, providers...)
	report.Failures = failures

	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return report, err
		}

		// Для файловой базы каталог — место метки рядом с .1CD.
		// Родословную от СУБД пока не дочитываем (см. коммент к CycleReport).
		markerDir := ""
		if candidate.Kind == KindFile {
			markerDir = candidate.Path
			// «Что за база» — отдельный вопрос от «есть ли база»: сбой чтения
			// конфигурации не должен превращаться в необнаруженную базу.
			if prober != nil {
				if info, ok := prober.Probe(ctx, filepath.Join(candidate.Path, DatabaseFile)); ok {
					candidate.ConfigName, candidate.ConfigVersion = info.Name, info.Version
					candidate.ConfigFormat, candidate.ConfigTables = info.Format, info.Tables
					candidate.ConfigIncomplete = info.Incomplete
				}
			}
		}

		result, err := Ingest(ctx, db, candidate, "", markerDir)
		if err != nil {
			report.IngestErrors[candidate.Coordinate] = err
			continue
		}
		report.Outcomes = append(report.Outcomes, result)
	}
	return report, nil
}

// MarkMissing помечает пропавшими источники, которых сканер должен был увидеть,
// но не увидел (§6.3: исчезновение → LOST + автопауза + алерт).
//
// Осторожно с частичным сканом: если гоняли только файловый поставщик,
// клиент-серверные базы «не найдены» не потому, что исчезли, — их просто никто
// не искал. Поэтому помечаем только источники тех типов, что реально
// сканировались в этом проходе, и только видимые ранее (OK/DEGRADED).
// parked/ignored/absorbed/displaced не трогаем: их состояние осмысленно.
//
// Файловая база помечается, только если её каталог лежит под одним из
// fileRoots (v1.24): каталог убрали из поиска — там перестали искать, а не
// базы пропали. Вызывающий исключает из scannedKinds типы, чей поставщик в
// этом проходе упал: не прочитанный реестр — не «базы исчезли».
func MarkMissing(ctx context.Context, db *sql.DB, report CycleReport, scannedKinds map[string]bool, fileRoots []string) ([]string, error) {
	if len(scannedKinds) == 0 {
		return nil, nil
	}

	seen := map[string]bool{}
	for _, o := range report.Outcomes {
		if o.SourceID != "" {
			seen[o.SourceID] = true
		}
	}
	var roots []string
	for _, root := range fileRoots {
		if norm, _ := NormalizePath(root); norm != "" {
			roots = append(roots, norm)
		}
	}
	underRoots := func(coordinate string) bool {
		for _, root := range roots {
			if coordinate == root || strings.HasPrefix(coordinate, strings.TrimSuffix(root, "/")+"/") {
				return true
			}
		}
		return false
	}

	rows, err := db.QueryContext(ctx,
		`SELECT native_id, source_type, normalized_coordinate FROM R_Sources WHERE status IN ('OK','DEGRADED')`)
	if err != nil {
		return nil, fmt.Errorf("выбрать видимые источники: %w", err)
	}
	defer rows.Close()

	var missing []string
	for rows.Next() {
		var id, kind, coordinate string
		if err := rows.Scan(&id, &kind, &coordinate); err != nil {
			return nil, fmt.Errorf("разобрать источник: %w", err)
		}
		if seen[id] || !scannedKinds[kind] {
			continue
		}
		if kind == KindFile && !underRoots(coordinate) {
			continue
		}
		missing = append(missing, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("выбрать видимые источники: %w", err)
	}

	for _, id := range missing {
		// Причина неизвестна — это LOST, не DISPLACED (у того причина известна).
		// Автопауза политики следует из статуса: планировщик не трогает не-OK.
		if _, err := db.ExecContext(ctx,
			`UPDATE R_Sources SET status = 'LOST' WHERE native_id = ?`, id); err != nil {
			return missing, fmt.Errorf("пометить источник %s пропавшим: %w", id, err)
		}
	}
	return missing, nil
}
