package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Ограничитель параллельности копий (v1.45).
//
// Два независимых правила, оба проверяются ДО того, как задача начнёт работу:
//
//  1. Предел политики: сколько копий по этой версии политики может идти
//     одновременно (по умолчанию 1). Включили 3 — планировщик пустит три и
//     придержит остальные до следующего прохода.
//  2. Один экземпляр СУБД — одна копия. Две базы одного SQL Server одновременно
//     конкурируют за диск и tempdb; выигрыша по времени нет, а таймауты и
//     упавшие копии — есть. Это правило сильнее предела политики: даже с
//     max_parallel=4 базы одного экземпляра пойдут по очереди.
//
// Ожидание — не ошибка: задача просто остаётся на следующий проход, и оператор
// видит причину («предел политики», «на этом сервере СУБД уже идёт копия»).

// ErrServerBusy — на этом экземпляре СУБД уже идёт копия. Не поломка, а
// очередь: планировщик подождёт, а ручной запуск честно скажет оператору.
var ErrServerBusy = errors.New("на этом экземпляре СУБД уже идёт копия")

// WaitReason — почему задача не началась в этот проход.
type WaitReason struct {
	SourceID string
	Reason   string
}

// canStart проверяет оба правила и возвращает причину отказа словами.
func (s *Scheduler) canStart(ctx context.Context, src ProtectedSource) (bool, string, error) {
	limit := src.MaxParallel
	if limit <= 0 {
		limit = 1
	}
	if limit > 4 {
		limit = 4
	}

	var runningSame int
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM D_BackupTasks
		  WHERE status = 'RUNNING' AND policy_id = ? AND policy_version = ?`,
		src.PolicyID, src.PolicyVersion).Scan(&runningSame); err != nil {
		return false, "", fmt.Errorf("посчитать идущие копии политики %s: %w", src.PolicyID, err)
	}
	if runningSame >= limit {
		return false, fmt.Sprintf("предел политики: идут %d из %d", runningSame, limit), nil
	}

	// Один экземпляр СУБД — одна копия. Хост берём из координаты: у
	// клиент-серверных это адрес сервера, у файловых правила нет (VSS работает
	// с томом, и две файловые базы на одном томе — такая же конкуренция).
	host := hostOf(src.Coordinate)
	if host == "" || src.Engine == "" || src.Engine == "NONE" {
		return true, "", nil
	}
	busy, err := s.serverBusy(ctx, src.NativeID, host)
	if err != nil {
		return false, "", err
	}
	if busy {
		return false, "на сервере " + strings.ToUpper(host) + " уже идёт копия", nil
	}
	return true, "", nil
}

// serverBusy — идёт ли копия другой базы с того же хоста.
//
// Сравнение в Go, а не в SQL: LIKE по хосту путал бы `sql1` и `sql10`, а
// разбирать координату в SQLite — заведомо хрупко.
func (s *Scheduler) serverBusy(ctx context.Context, sourceID, host string) (bool, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT t.source_ref, COALESCE(s.normalized_coordinate, '')
		   FROM D_BackupTasks t
		   LEFT JOIN R_Sources s ON s.native_id = t.source_ref
		  WHERE t.status = 'RUNNING' AND t.source_ref <> ?`, sourceID)
	if err != nil {
		return false, fmt.Errorf("посмотреть идущие копии: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, coordinate string
		if err := rows.Scan(&id, &coordinate); err != nil {
			return false, fmt.Errorf("разобрать идущую копию: %w", err)
		}
		if strings.EqualFold(hostOf(coordinate), host) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// busySourceRef — источник, из-за которого ждём (для понятного текста
// оператору). Пусто, если ждём не из-за сервера.
func (s *Scheduler) busySourceRef(ctx context.Context, sourceID, host string) string {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT t.source_ref, COALESCE(s.name, ''), COALESCE(s.normalized_coordinate, '')
		   FROM D_BackupTasks t
		   LEFT JOIN R_Sources s ON s.native_id = t.source_ref
		  WHERE t.status = 'RUNNING' AND t.source_ref <> ?`, sourceID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, coordinate string
		if err := rows.Scan(&id, &name, &coordinate); err != nil {
			return ""
		}
		if strings.EqualFold(hostOf(coordinate), host) {
			if name == "" {
				return id
			}
			return name
		}
	}
	return ""
}
