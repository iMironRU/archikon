package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/pkg/sdk"
)

// destinationRow — хранилище, как его хранит проекция: из него собирается
// намерение Destination целиком при правке одного поля.
type destinationRow struct {
	name, pluginType, endpoint, capabilities string
	bps                                      sql.NullInt64
	schedule                                 sql.NullString
}

func (s *Server) loadDestination(ctx context.Context, id string) (destinationRow, error) {
	var d destinationRow
	err := s.DB.QueryRowContext(ctx,
		`SELECT name, plugin_type, connection_endpoint, capabilities_json, throttle_bps, throttle_schedule
		   FROM R_Destinations WHERE id = ?`, id,
	).Scan(&d.name, &d.pluginType, &d.endpoint, &d.capabilities, &d.bps, &d.schedule)
	return d, err
}

func (d destinationRow) intent(endpoint json.RawMessage) intent.Destination {
	event := intent.Destination{
		Name:         d.name,
		PluginType:   d.pluginType,
		Endpoint:     endpoint,
		Capabilities: json.RawMessage(d.capabilities),
	}
	if d.bps.Valid && d.bps.Int64 > 0 {
		event.ThrottleBPS = &d.bps.Int64
	}
	if d.schedule.Valid && d.schedule.String != "" {
		event.ThrottleSchedule = json.RawMessage(d.schedule.String)
	}
	return event
}

// handleDestinationAccess — сменить доступ к хранилищу (v1.23): креды и/или,
// у SFTP, отпечаток ключа сервера. Адрес и путь не меняются: точки привязаны
// к хранилищу, и другой сервер под тем же хранилищем — каталог, который врёт.
// Сначала проба с новым доступом; не прошла — ничего не сохраняется, пока
// оператор не попросит сохранить всё равно.
func (s *Server) handleDestinationAccess(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Credentials json.RawMessage `json:"credentials,omitempty"`
		HostKey     string          `json:"host_key,omitempty"`
		Force       bool            `json:"force,omitempty"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	body.HostKey = strings.TrimSpace(body.HostKey)
	hasCreds := len(body.Credentials) > 0 && string(body.Credentials) != "null"
	if !hasCreds && body.HostKey == "" {
		writeError(w, http.StatusBadRequest, "нечего менять: нужны новые креды или ключ сервера")
		return
	}

	id := r.PathValue("id")
	d, err := s.loadDestination(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "хранилище не найдено")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	endpoint := json.RawMessage(d.endpoint)
	if body.HostKey != "" {
		if d.pluginType != sdk.StorageSFTP {
			writeError(w, http.StatusBadRequest, "ключ сервера бывает только у SFTP")
			return
		}
		if !strings.HasPrefix(body.HostKey, "SHA256:") {
			writeError(w, http.StatusBadRequest, "отпечаток ключа сервера — вида SHA256:…")
			return
		}
		var cfg map[string]any
		if err := json.Unmarshal(endpoint, &cfg); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		cfg["host_key"] = body.HostKey
		if endpoint, err = json.Marshal(cfg); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Формат отпечатка проверяет плагин — тот же, что при создании.
		if err := runtime.ValidateEndpoint(d.pluginType, endpoint); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	keyring, err := s.Instance.Keyring()
	if err != nil {
		writeError(w, http.StatusLocked, err.Error())
		return
	}
	creds := body.Credentials
	if !hasCreds {
		creds, err = keyring.Secret(r.Context(), crypto.ScopeDestination, id)
		if err != nil && !errors.Is(err, crypto.ErrSecretNotFound) {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	// Проба — та же, что у создания: плагин без сети, затем замер места.
	probeErr := probeStorage(r.Context(), d.pluginType, endpoint, creds)
	if probeErr != nil && !body.Force {
		s.logf("роль %s: смена доступа к хранилищу %s: проба не прошла, не сохранено: %s", roleOf(r.Context()), id, probeErr)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "saved": false,
			"space": &spaceView{Error: probeErr.Error(), CheckedAt: time.Now().UTC()},
		})
		return
	}

	if body.HostKey != "" {
		if err := s.recordIntent(r, intent.EntityDestination, id, intent.ActionUpdate, d.intent(endpoint)); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if hasCreds {
		if err := keyring.SaveSecret(r.Context(), crypto.ScopeDestination, id, body.Credentials); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.Registry.Invalidate(id)

	// Замер с сохранённым доступом — карточка хранилища сразу видит итог.
	rep := core.MeasureSpace(r.Context(), s.DB, s.Registry, id, time.Now())
	view := &spaceView{Unlimited: rep.Unlimited, Error: rep.Err, CheckedAt: rep.CheckedAt}
	if rep.Err == "" && !rep.Unlimited {
		view.FreeBytes, view.TotalBytes = &rep.Free, &rep.Total
	}
	what := []string{}
	if hasCreds {
		what = append(what, "креды")
	}
	if body.HostKey != "" {
		what = append(what, "ключ сервера "+body.HostKey)
	}
	// Что сменили — в журнал API можно, сами креды — никогда.
	s.logf("роль %s: доступ к хранилищу %s сменён (%s): %s", roleOf(r.Context()), id, strings.Join(what, ", "), okOr(rep.Err))
	writeJSON(w, http.StatusOK, map[string]any{"ok": rep.Err == "", "saved": true, "space": view})
}

// probeStorage — поднять плагин и замерить место с данными кредами.
func probeStorage(ctx context.Context, pluginType string, endpoint, creds json.RawMessage) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	storage, err := runtime.BuildStorage(pluginType, endpoint)
	if err != nil {
		return err
	}
	_, _, err = storage.CheckQuota(ctx, creds)
	return err
}

// errDestinationInUse — почему хранилище нельзя удалить.
var errDestinationInUse = errors.New("хранилище используется")

// destinationUse — что держит хранилище: точки (в любом состоянии — каталог
// помнит и истёкшие, инв. 1, 5), действующие политики, самобэкап.
func (s *Server) destinationUse(ctx context.Context, id string) (string, error) {
	var points int
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM R_RecoveryPoints WHERE destination_ref = ?`, id).Scan(&points); err != nil {
		return "", err
	}
	if points > 0 {
		return fmt.Sprintf("на нём копий: %d — каталог их помнит; такое хранилище можно только перестать использовать",
			points), nil
	}

	rows, err := s.DB.QueryContext(ctx,
		`SELECT name, destinations_json FROM R_Policies WHERE is_active = 1`)
	if err != nil {
		return "", err
	}
	var users []string
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			rows.Close()
			return "", err
		}
		var ids []string
		if json.Unmarshal([]byte(raw), &ids) == nil {
			for _, d := range ids {
				if d == id {
					users = append(users, "«"+name+"»")
				}
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(users) > 0 {
		return "его выбирает политика " + strings.Join(users, ", ") + " — сначала смените хранилище в политике", nil
	}

	if s.SelfBackup != nil {
		if st, err := s.SelfBackup.Status(ctx); err == nil && st.DestinationID == id {
			return "в него пишет самобэкап — сначала выберите для самобэкапа другое хранилище", nil
		}
	}
	return "", nil
}

// handleDeleteDestination — удалить неиспользованное хранилище (v1.23):
// заведённое с ошибкой или так и не понадобившееся.
func (s *Server) handleDeleteDestination(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d, err := s.loadDestination(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "хранилище не найдено")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	reason, err := s.destinationUse(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if reason != "" {
		writeError(w, http.StatusConflict, fmt.Sprintf("%s: %s", errDestinationInUse, reason))
		return
	}
	keyring, err := s.Instance.Keyring()
	if err != nil {
		writeError(w, http.StatusLocked, err.Error())
		return
	}
	if err := s.recordIntent(r, intent.EntityDestination, id, intent.ActionDelete, nil); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err := keyring.DeleteSecret(r.Context(), crypto.ScopeDestination, id); err != nil && !errors.Is(err, crypto.ErrSecretNotFound) {
		s.logf("роль %s: хранилище %s удалено, но креды не стёрты: %v", roleOf(r.Context()), id, err)
	}
	s.Registry.Invalidate(id)
	s.logf("роль %s: хранилище %s («%s») удалено", roleOf(r.Context()), id, d.name)
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "deleted": "true"})
}
