package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/archikon/archikon/pkg/sdk"
)

// Решения оператора о природе источника (мастер §6.4).
const (
	DecisionAdoptAsFork = "ADOPT_AS_FORK"
	DecisionReject      = "REJECT_IGNORE"
	DecisionKeepParked  = "KEEP_PARKED"
)

// Статусы источника, которыми распоряжается распознавание.
const (
	StatusOK      = "OK"
	StatusParked  = "PARKED"
	StatusIgnored = "IGNORED"
)

// Роли источника — проекция над документами признания природы.
const (
	RoleOriginal = "ORIGINAL"
	RoleCopy     = "COPY"
	RoleFork     = "FORK"
)

var (
	ErrUnknownDecision = errors.New("неизвестное решение по природе источника")
	ErrNoPendingCase   = errors.New("по источнику нет ожидающего решения")
)

// PendingDecision — вопрос, ждущий ответа оператора.
//
// В UI это счётчик и карточка, а не алерт: поток «похоже на копию» иначе
// утопил бы дежурного в шуме (§11.4).
type PendingDecision struct {
	RecognitionID   string
	SourceID        string
	SourceName      string
	Coordinate      string
	LineageID       string
	LineageName     string
	DetectionMethod string
}

// PendingDecisions — что ждёт ответа. Один вопрос за раз (§13.1), поэтому
// вызывающий обычно берёт первый.
func PendingDecisions(ctx context.Context, db *sql.DB) ([]PendingDecision, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT r.id, r.source_ref, s.name, s.normalized_coordinate,
		        r.lineage_ref, COALESCE(l.name, ''), r.detection_method
		   FROM D_LineageRecognitions r
		   JOIN R_Sources s ON s.native_id = r.source_ref
		   LEFT JOIN R_Sources l ON l.native_id = r.lineage_ref
		  WHERE r.operator_decision = 'PENDING'
		  ORDER BY r.created_at`)
	if err != nil {
		return nil, fmt.Errorf("прочитать ожидающие решения: %w", err)
	}
	defer rows.Close()

	var out []PendingDecision
	for rows.Next() {
		var d PendingDecision
		if err := rows.Scan(&d.RecognitionID, &d.SourceID, &d.SourceName, &d.Coordinate,
			&d.LineageID, &d.LineageName, &d.DetectionMethod); err != nil {
			return nil, fmt.Errorf("разобрать ожидающее решение: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("прочитать ожидающие решения: %w", err)
	}
	return out, nil
}

// Decide проводит решение оператора и материализует проекцию (§5.5 design-doc).
//
// Переход природы совершает оператор, а не автомат (инв. 12): авто-усыновление
// означало бы захват чужой базы под свою защиту. Система лишь предлагает.
//
// Правда — в документе; role/lineage_ref в справочнике источника это его кэш,
// поэтому обновляются они здесь же и одной транзакцией.
func Decide(
	ctx context.Context, db *sql.DB, sourceID, decision, policyID string, policyVersion int,
) error {
	var (
		role   string
		status string
	)
	switch decision {
	case DecisionAdoptAsFork:
		// Усыновлённая копия становится самостоятельной линией и бэкапится
		// как отдельный источник.
		role, status = RoleFork, StatusOK
	case DecisionReject:
		// «Знаю, что копия» — алерт гашен навсегда (§5.1 мастера).
		role, status = RoleCopy, StatusIgnored
	case DecisionKeepParked:
		role, status = RoleCopy, StatusParked
	default:
		return fmt.Errorf("%w: %q", ErrUnknownDecision, decision)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("начать транзакцию решения: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		recognitionID string
		lineageRef    string
	)
	err = tx.QueryRowContext(ctx,
		`SELECT id, lineage_ref FROM D_LineageRecognitions
		  WHERE source_ref = ? AND operator_decision = 'PENDING'
		  ORDER BY created_at LIMIT 1`, sourceID).Scan(&recognitionID, &lineageRef)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrNoPendingCase, sourceID)
	}
	if err != nil {
		return fmt.Errorf("найти ожидающее решение по источнику %s: %w", sourceID, err)
	}

	nature := RoleCopy
	if decision == DecisionAdoptAsFork {
		nature = RoleFork
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE D_LineageRecognitions
		    SET operator_decision = ?, nature = ?, decided_at = CURRENT_TIMESTAMP
		  WHERE id = ?`, shortDecision(decision), nature, recognitionID); err != nil {
		return fmt.Errorf("провести решение %s: %w", recognitionID, err)
	}

	// Материализация проекции. Политику назначаем только усыновлённому:
	// припаркованную копию мы не бэкапим по определению.
	if decision == DecisionAdoptAsFork && policyID != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE R_Sources SET role = ?, lineage_ref = ?, status = ?,
			                      active_policy_id = ?, active_policy_version = ?
			  WHERE native_id = ?`,
			role, lineageRef, status, policyID, policyVersion, sourceID); err != nil {
			return fmt.Errorf("обновить источник %s: %w", sourceID, err)
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE R_Sources SET role = ?, lineage_ref = ?, status = ?,
			                      active_policy_id = NULL, active_policy_version = NULL
			  WHERE native_id = ?`, role, lineageRef, status, sourceID); err != nil {
			return fmt.Errorf("обновить источник %s: %w", sourceID, err)
		}
	}

	// Ответ запоминается: повторный скан той же координаты больше не спросит
	// (§5.5, анти-фатиг).
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO S_CoordinateBindings
		 (normalized_coordinate, native_id, confirmed_by_operator, confirmed_at)
		 SELECT normalized_coordinate, native_id, 1, CURRENT_TIMESTAMP
		   FROM R_Sources WHERE native_id = ?
		 ON CONFLICT(normalized_coordinate) DO UPDATE SET
		     native_id = excluded.native_id,
		     confirmed_by_operator = 1,
		     confirmed_at = CURRENT_TIMESTAMP`, sourceID); err != nil {
		return fmt.Errorf("запомнить привязку координаты источника %s: %w", sourceID, err)
	}

	return tx.Commit()
}

// RegisterCopyCandidate заводит вопрос оператору и паркует найденную копию.
//
// Governance-алерт поднимается здесь же: обнаружена полная копия защищаемых
// данных там, где её раньше не было, — это новая поверхность утечки (§11.2),
// и молчать об этом нельзя независимо от того, что решит оператор.
func RegisterCopyCandidate(
	ctx context.Context, db *sql.DB, sourceID, lineageID, detectionMethod string,
) (string, error) {
	recognitionID := uuid.NewString()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("начать транзакцию распознавания: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO D_LineageRecognitions
		 (id, source_ref, lineage_ref, nature, detection_method, operator_decision)
		 VALUES (?,?,?,?,?, 'PENDING')`,
		recognitionID, sourceID, lineageID, RoleCopy, detectionMethod); err != nil {
		return "", fmt.Errorf("зафиксировать распознавание: %w", err)
	}
	// Копии по умолчанию не архивируем (§6.4).
	if _, err := tx.ExecContext(ctx,
		`UPDATE R_Sources SET role = ?, lineage_ref = ?, status = ? WHERE native_id = ?`,
		RoleCopy, lineageID, StatusParked, sourceID); err != nil {
		return "", fmt.Errorf("припарковать источник %s: %w", sourceID, err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("зафиксировать распознавание: %w", err)
	}

	if err := Raise(ctx, db, Alert{
		Class:    sdk.ClassGovernance,
		Type:     "COPY_DETECTED",
		Severity: sdk.SeverityMedium,
		SourceID: sourceID,
		Payload: map[string]any{
			"линия":   lineageID,
			"способ":  detectionMethod,
			"решение": "ожидает оператора",
		},
	}); err != nil {
		return recognitionID, err
	}
	return recognitionID, nil
}

// shortDecision переводит решение API в значение колонки документа.
func shortDecision(decision string) string {
	switch decision {
	case DecisionAdoptAsFork:
		return "ADOPT"
	case DecisionReject:
		return "REJECT"
	default:
		return "KEEP_PARKED"
	}
}
