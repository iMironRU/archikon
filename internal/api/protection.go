package api

import (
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
	source, err := s.loadSource(r.Context(), sourceID)
	if errors.Is(err, errSourceNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	engine := source.Engine
	// Копию под защиту берут только усыновлением (инв. 12): это решение
	// оператора о природе базы, а не побочный эффект назначения политики.
	if source.Role == "COPY" || source.Status == "PARKED" || source.Status == "IGNORED" {
		writeError(w, http.StatusConflict,
			"источник распознан как копия: взять под защиту можно только решением «усыновить как форк»")
		return
	}

	var (
		methodClass string
		active      int
		rawDests    string
	)
	err = s.DB.QueryRowContext(r.Context(),
		`SELECT method_class, is_active, destinations_json FROM R_Policies WHERE id = ? AND version = ?`,
		body.PolicyID, body.PolicyVersion).Scan(&methodClass, &active, &rawDests)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "версия политики не найдена")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if active != 1 {
		writeError(w, http.StatusConflict, "версия политики не активна: назначать можно только действующую")
		return
	}

	var dests []string
	if err := json.Unmarshal([]byte(rawDests), &dests); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("разобрать назначения политики: %v", err))
		return
	}
	if len(dests) == 0 {
		writeError(w, http.StatusUnprocessableEntity, "у политики нет назначений: копии некуда класть")
		return
	}
	_, method, err := s.Methods(engine, methodClass)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	// Desired-состояние целиком: настройки метода остаются как были (v1.3).
	policyID, policyVersion := body.PolicyID, body.PolicyVersion
	desired := source.Desired
	desired.ActivePolicyID, desired.ActivePolicyVersion = &policyID, &policyVersion
	if err := s.recordIntent(r, intent.EntitySourceDesired, sourceID, intent.ActionUpdate, desired); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("роль %s: источник %s под защиту политикой %s v%d (метод %s)",
		roleOf(r.Context()), sourceID, policyID, policyVersion, method)
	writeJSON(w, http.StatusOK, map[string]any{
		"source_id":      sourceID,
		"policy_id":      policyID,
		"policy_version": policyVersion,
		"method":         method,
	})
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
