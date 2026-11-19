package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/pkg/sdk"
)

// policyView — версия политики целиком: форме новой версии нужны все поля
// текущей (v1.10).
type policyView struct {
	ID                string          `json:"id"`
	Version           int             `json:"version"`
	Name              string          `json:"name"`
	Active            bool            `json:"active"`
	Cron              string          `json:"cron_schedule"`
	Timezone          string          `json:"timezone"`
	MethodClass       string          `json:"method_class"`
	Retention         string          `json:"retention_preset"`
	RetentionGFS      json.RawMessage `json:"retention_gfs"`
	VerificationRules json.RawMessage `json:"verification_rules"`
	EncryptionEnabled bool            `json:"encryption_enabled"`
	NamingTemplate    string          `json:"naming_template"`
	// MaxParallel — сколько копий по этой политике идёт одновременно (v1.45).
	MaxParallel  int             `json:"max_parallel"`
	Destinations json.RawMessage `json:"destinations"`
	CreatedAt    time.Time       `json:"created_at"`

	// Последствия правки — UI показывает их ДО создания версии (мастер
	// §10.4): сколько источников перейдёт на новую версию и сколько точек
	// доживут по прежней схеме. Считаются по политике, а не по версии.
	SourcesCount     int `json:"sources_count"`
	AlivePointsCount int `json:"alive_points_count"`
	// VersionPointsCount — живые точки, снятые именно этой версией (v1.15):
	// по её схеме хранения они и доживают.
	VersionPointsCount int `json:"version_points_count"`

	// NextRunAt — ближайший слот расписания от «сейчас», у действующей версии
	// (v1.13): «ближайшая копия — завтра в 03:00».
	NextRunAt *time.Time `json:"next_run_at,omitempty"`
}

func (s *Server) handlePolicies(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT p.id, p.version, p.name, p.is_active, p.cron_schedule, p.timezone, p.method_class,
		        p.retention_preset, p.retention_gfs, p.verification_rules, p.encryption_enabled,
		        p.naming_template, p.destinations_json, p.created_at, COALESCE(p.max_parallel, 1),
		        (SELECT COUNT(*) FROM R_Sources s WHERE s.active_policy_id = p.id),
		        (SELECT COUNT(*) FROM R_RecoveryPoints rp
		           JOIN D_BackupTasks t ON t.id = rp.task_ref
		          WHERE t.policy_id = p.id AND rp.artifact_state = 'ALIVE'),
		        (SELECT COUNT(*) FROM R_RecoveryPoints rp
		           JOIN D_BackupTasks t ON t.id = rp.task_ref
		          WHERE t.policy_id = p.id AND t.policy_version = p.version AND rp.artifact_state = 'ALIVE')
		   FROM R_Policies p ORDER BY p.id, p.version`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	out := []policyView{}
	for rows.Next() {
		var (
			item              policyView
			active, encrypted int
			gfs, rules, dests string
		)
		if err := rows.Scan(&item.ID, &item.Version, &item.Name, &active, &item.Cron,
			&item.Timezone, &item.MethodClass, &item.Retention, &gfs, &rules, &encrypted,
			&item.NamingTemplate, &dests, &item.CreatedAt, &item.MaxParallel,
			&item.SourcesCount, &item.AlivePointsCount, &item.VersionPointsCount); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.Active = active == 1
		item.EncryptionEnabled = encrypted == 1
		item.RetentionGFS = json.RawMessage(gfs)
		item.VerificationRules = json.RawMessage(rules)
		item.Destinations = json.RawMessage(dests)
		item.CreatedAt = item.CreatedAt.UTC()
		if item.Active {
			if next, err := core.NextSlot(item.Cron, item.Timezone, time.Now()); err == nil {
				at := next.UTC()
				item.NextRunAt = &at
			}
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreatePolicy(w http.ResponseWriter, r *http.Request) {
	var payload intent.Policy
	if err := decodeBody(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать политику: "+err.Error())
		return
	}
	if status, err := s.validatePolicy(r.Context(), payload); err != nil {
		writeError(w, status, err.Error())
		return
	}

	id := uuid.NewString()
	if err := s.recordIntent(r, intent.EntityPolicy, id, intent.ActionCreate, payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "version": 1})
}

// handlePolicyVersion добавляет версию политики.
//
// Смена retention НЕ ретроактивна (§5.4): существующие точки доживают по своим
// флагам. Ответ несёт число таких точек, и UI обязан его показать — иначе
// интерфейс говорит одно, а поведение другое.
//
// Источники политики переходят на новую версию (v1.10), поэтому она
// проверяется как назначение (§8.5): несбыточная для какого-то из источников
// версия — отказ сразу, с именами источников, а не упавшие ночью задачи.
func (s *Server) handlePolicyVersion(w http.ResponseWriter, r *http.Request) {
	var payload intent.Policy
	if err := decodeBody(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать политику: "+err.Error())
		return
	}

	policyID := r.PathValue("id")
	var exists int
	if err := s.DB.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM R_Policies WHERE id = ?`, policyID).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if exists == 0 {
		writeError(w, http.StatusNotFound, "политика не найдена")
		return
	}
	if status, err := s.validatePolicy(r.Context(), payload); err != nil {
		writeError(w, status, err.Error())
		return
	}

	sources, err := s.policySources(r.Context(), policyID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(sources) > 0 && len(payload.Destinations) == 0 {
		writeError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("у версии нет назначений, а политикой защищено источников: %d — их копиям некуда класть", len(sources)))
		return
	}
	var misfits []string
	for _, src := range sources {
		if _, _, err := s.Methods(src.engine, payload.MethodClass); err != nil {
			misfits = append(misfits, fmt.Sprintf("%s (%s)", src.name, src.engine))
		}
	}
	if len(misfits) > 0 {
		writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf(
			"метод «%s» не подходит источникам политики: %s — снимите их с политики или выберите другой метод",
			payload.MethodClass, strings.Join(misfits, ", ")))
		return
	}

	affected, err := s.pointsUnderOldSchema(r, policyID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.recordIntent(r, intent.EntityPolicy, policyID, intent.ActionUpdate, payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var version int
	if err := s.DB.QueryRowContext(r.Context(),
		`SELECT MAX(version) FROM R_Policies WHERE id = ?`, policyID).Scan(&version); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("роль %s: политика %s v%d, источников переведено %d, точек по прежней схеме %d",
		roleOf(r.Context()), policyID, version, len(sources), affected)

	body := map[string]any{
		"version":               version,
		"affected_points_count": affected,
		"sources_moved":         len(sources),
	}
	if affected > 0 {
		body["warning"] = fmt.Sprintf(
			"новая схема — для будущих копий; уже снятые точки (%d) доживут по прежней", affected)
	}
	writeJSON(w, http.StatusCreated, body)
}

// validatePolicy — отказ при настройке, а не на тике (v1.10): расписание,
// пояс, retention, метод и существование назначений. Возвращает код ответа.
func (s *Server) validatePolicy(ctx context.Context, p intent.Policy) (int, error) {
	if strings.TrimSpace(p.Name) == "" {
		return http.StatusBadRequest, errors.New("у политики нет имени")
	}
	switch p.MethodClass {
	case sdk.ClassSnapshot, sdk.ClassPhysical, sdk.ClassLogical:
	default:
		return http.StatusBadRequest, fmt.Errorf("неизвестный класс метода %q", p.MethodClass)
	}
	if err := core.ValidateSchedule(p.CronSchedule, p.Timezone); err != nil {
		return http.StatusBadRequest, err
	}
	if err := core.ValidateRetention(p.RetentionPreset, p.RetentionGFS); err != nil {
		return http.StatusBadRequest, err
	}
	for _, dest := range p.Destinations {
		var n int
		if err := s.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM R_Destinations WHERE id = ?`, dest).Scan(&n); err != nil {
			return http.StatusInternalServerError, err
		}
		if n == 0 {
			return http.StatusUnprocessableEntity, fmt.Errorf("назначение %s не найдено", dest)
		}
	}
	return http.StatusOK, nil
}

type policySource struct{ id, name, engine string }

// policySources — источники, защищённые политикой (любой её версией: и те,
// что застряли на погашенной до v1.10, перейдут на новую).
func (s *Server) policySources(ctx context.Context, policyID string) ([]policySource, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT native_id, name, engine FROM R_Sources WHERE active_policy_id = ? ORDER BY name`, policyID)
	if err != nil {
		return nil, fmt.Errorf("прочитать источники политики %s: %w", policyID, err)
	}
	defer rows.Close()
	var out []policySource
	for rows.Next() {
		var src policySource
		if err := rows.Scan(&src.id, &src.name, &src.engine); err != nil {
			return nil, fmt.Errorf("разобрать источник политики: %w", err)
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

func (s *Server) pointsUnderOldSchema(r *http.Request, policyID string) (int, error) {
	var affected int
	err := s.DB.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM R_RecoveryPoints p
		   JOIN D_BackupTasks t ON t.id = p.task_ref
		  WHERE t.policy_id = ? AND p.artifact_state = 'ALIVE'`, policyID).Scan(&affected)
	if err != nil {
		return 0, fmt.Errorf("посчитать точки прежней схемы: %w", err)
	}
	return affected, nil
}
