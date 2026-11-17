package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/archikon/archikon/internal/intent"
)

// handleProtect берёт источник под защиту — назначает ему версию политики.
//
// Это намерение (SourceDesired), а не правка проекции: оно уходит в журнал,
// в самобэкап и git-экспорт (инв. 13, 15).
//
// Несбыточная комбинация отсекается здесь, а не в ночной задаче (§8.5):
// политика, у класса метода которой нет реализации под движок источника,
// или политика без назначений — отказ с причиной сразу.
func (s *Server) handleProtect(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PolicyID      string `json:"policy_id"`
		PolicyVersion int    `json:"policy_version"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	if body.PolicyID == "" || body.PolicyVersion <= 0 {
		writeError(w, http.StatusBadRequest, "нужны policy_id и policy_version")
		return
	}

	sourceID := r.PathValue("id")
	method, status, err := s.protectOne(r.Context(), sourceID, body.PolicyID, body.PolicyVersion)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source_id":      sourceID,
		"policy_id":      body.PolicyID,
		"policy_version": body.PolicyVersion,
		"method":         method,
	})
}

// protectOne — назначить версию политики источнику со всеми проверками.
//
// Вынесено отдельно от HTTP-обвязки, потому что тем же путём идёт массовый
// приём (v1.34): у одиночного и пакетного приёма не должно быть двух разных
// представлений о том, что можно взять под защиту.
func (s *Server) protectOne(ctx context.Context, sourceID, policyID string, policyVersion int) (string, int, error) {
	source, err := s.loadSource(ctx, sourceID)
	if errors.Is(err, errSourceNotFound) {
		return "", http.StatusNotFound, err
	}
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	// Копию под защиту берут только усыновлением (инв. 12): это решение
	// оператора о природе базы, а не побочный эффект назначения политики.
	if source.Role == "COPY" || source.Status == "PARKED" || source.Status == "IGNORED" {
		return "", http.StatusConflict,
			errors.New("источник распознан как копия: взять под защиту можно только решением «усыновить как форк»")
	}

	method, status, err := s.assignablePolicy(ctx, source.Engine, policyID, policyVersion)
	if err != nil {
		return "", status, err
	}

	// Desired-состояние целиком: настройки метода остаются как были (v1.3).
	version := policyVersion
	desired := source.Desired
	desired.ActivePolicyID, desired.ActivePolicyVersion = &policyID, &version
	if err := s.recordIntentCtx(ctx, intent.EntitySourceDesired, sourceID, intent.ActionUpdate, desired); err != nil {
		return "", http.StatusBadRequest, err
	}
	s.logf("роль %s: источник %s под защиту политикой %s v%d (метод %s)",
		roleOf(ctx), sourceID, policyID, policyVersion, method)
	return method, http.StatusOK, nil
}

// assignablePolicy — можно ли назначить версию политики источнику с этим
// движком. Несбыточная комбинация отсекается при назначении, а не в ночной
// задаче (§8.5): версия не действует, у политики нет назначений, у класса
// метода нет реализации под движок. Возвращает имя подобранной реализации, а
// при отказе — код ответа и причину.
func (s *Server) assignablePolicy(
	ctx context.Context, engine, policyID string, policyVersion int,
) (string, int, error) {
	var (
		methodClass string
		active      int
		rawDests    string
	)
	err := s.DB.QueryRowContext(ctx,
		`SELECT method_class, is_active, destinations_json FROM R_Policies WHERE id = ? AND version = ?`,
		policyID, policyVersion).Scan(&methodClass, &active, &rawDests)
	if errors.Is(err, sql.ErrNoRows) {
		return "", http.StatusNotFound, errors.New("версия политики не найдена")
	}
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	if active != 1 {
		return "", http.StatusConflict, errors.New("версия политики не активна: назначать можно только действующую")
	}

	var dests []string
	if err := json.Unmarshal([]byte(rawDests), &dests); err != nil {
		return "", http.StatusInternalServerError, fmt.Errorf("разобрать назначения политики: %w", err)
	}
	if len(dests) == 0 {
		return "", http.StatusUnprocessableEntity, errors.New("у политики нет назначений: копии некуда класть")
	}
	_, method, err := s.Methods(engine, methodClass)
	if err != nil {
		return "", http.StatusUnprocessableEntity, err
	}
	return method, http.StatusOK, nil
}

// handleUnprotect снимает источник с защиты. Точки остаются и доживают по
// своим флагам (инв. 5): снять защиту не значит удалить копии.
func (s *Server) handleUnprotect(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	var exists int
	if err := s.DB.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM R_Sources WHERE native_id = ?`, sourceID).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if exists == 0 {
		writeError(w, http.StatusNotFound, "источник не найден")
		return
	}
	if err := s.recordIntent(r, intent.EntitySourceDesired, sourceID, intent.ActionDelete, intent.SourceDesired{}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("роль %s: источник %s снят с защиты", roleOf(r.Context()), sourceID)
	writeJSON(w, http.StatusOK, map[string]string{"source_id": sourceID})
}
