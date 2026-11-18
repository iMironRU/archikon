package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/pkg/sdk"
	"github.com/google/uuid"
)

// Каналы уведомлений (мастер §11, design-doc v1.26): почта, Telegram, MAX.
// Описание без секретов — в журнал намерений, секреты — в S_Secrets.

type channelView struct {
	ID                string          `json:"id"`
	Name              string          `json:"name"`
	PluginType        string          `json:"plugin_type"`
	SubscribedClasses []string        `json:"subscribed_classes"`
	Config            json.RawMessage `json:"config"`
	Enabled           bool            `json:"enabled"`
	SubscribedSince   *time.Time      `json:"subscribed_since,omitempty"`
	HasSecret         bool            `json:"has_secret"`
	Delivery          deliveryView    `json:"delivery"`
}

// deliveryView — как канал доставляет: экран показывает, что он жив.
type deliveryView struct {
	Sent24h     int        `json:"sent_24h"`
	Pending     int        `json:"pending"`
	Failed      int        `json:"failed"`
	LastSentAt  *time.Time `json:"last_sent_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	LastErrorAt *time.Time `json:"last_error_at,omitempty"`
}

var knownClasses = map[string]bool{sdk.ClassOperational: true, sdk.ClassGovernance: true, sdk.ClassInfo: true}

// storedTime читает метку времени из ТЕКСТОВОЙ колонки: ядро пишет их
// CURRENT_TIMESTAMP («2006-01-02 15:04:05»), а не драйверным типом, поэтому
// sql.NullTime на таких колонках падает с «unsupported Scan, storing driver.Value
// type string into type *time.Time» — и список каналов перестаёт открываться
// ровно в тот момент, когда появилась первая доставка, то есть когда он нужнее
// всего. Понимаем оба вида: и sqlite-штамп, и RFC 3339.
func storedTime(s sql.NullString) *time.Time {
	if !s.Valid || strings.TrimSpace(s.String) == "" {
		return nil
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s.String); err == nil {
			at := t.UTC()
			return &at
		}
	}
	return nil
}

func (s *Server) handleChannels(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT c.id, c.name, c.plugin_type, c.subscribed_classes, c.config_json, c.enabled, c.subscribed_since,
		        EXISTS (SELECT 1 FROM S_Secrets WHERE scope = 'CHANNEL' AND owner_ref = c.id)
		   FROM R_NotificationChannels c ORDER BY c.name`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var out []channelView
	for rows.Next() {
		var (
			v       channelView
			classes string
			config  string
			enabled int
			since   sql.NullTime
		)
		if err := rows.Scan(&v.ID, &v.Name, &v.PluginType, &classes, &config, &enabled, &since, &v.HasSecret); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = json.Unmarshal([]byte(classes), &v.SubscribedClasses)
		v.Config, v.Enabled = json.RawMessage(config), enabled == 1
		v.SubscribedSince = utcPtr(since)
		out = append(out, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	covered := false
	for i := range out {
		v := &out[i]
		if v.SubscribedClasses == nil {
			v.SubscribedClasses = []string{}
		}
		if v.Enabled {
			for _, c := range v.SubscribedClasses {
				if c == sdk.ClassGovernance {
					covered = true
				}
			}
		}
		var lastSent, lastErrAt sql.NullString
		var lastErr sql.NullString
		if err := s.DB.QueryRowContext(r.Context(),
			`SELECT
			     COALESCE(SUM(status = 'SENT' AND sent_at >= datetime('now','-1 day')), 0),
			     COALESCE(SUM(status = 'PENDING'), 0),
			     COALESCE(SUM(status = 'FAILED'), 0),
			     MAX(sent_at)
			   FROM S_AlertDeliveries WHERE channel_ref = ?`, v.ID,
		).Scan(&v.Delivery.Sent24h, &v.Delivery.Pending, &v.Delivery.Failed, &lastSent); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		err := s.DB.QueryRowContext(r.Context(),
			`SELECT last_error, COALESCE(first_attempt_at, created_at) FROM S_AlertDeliveries
			  WHERE channel_ref = ? AND last_error IS NOT NULL AND status <> 'SENT'
			  ORDER BY next_attempt_at DESC LIMIT 1`, v.ID).Scan(&lastErr, &lastErrAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		v.Delivery.LastSentAt, v.Delivery.LastErrorAt = storedTime(lastSent), storedTime(lastErrAt)
		v.Delivery.LastError = lastErr.String
	}
	if out == nil {
		out = []channelView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": out, "governance_covered": covered})
}

// channelBody — то, что оператор присылает о канале.
type channelBody struct {
	Name              string          `json:"name"`
	PluginType        string          `json:"plugin_type"`
	SubscribedClasses []string        `json:"subscribed_classes"`
	Config            json.RawMessage `json:"config"`
	Credentials       json.RawMessage `json:"credentials,omitempty"`
	Enabled           *bool           `json:"enabled,omitempty"`
}

// validate — имя, классы и описание; плагин поднимается без сети.
func (b *channelBody) validate() error {
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" || utf8.RuneCountInString(b.Name) > 100 {
		return errors.New("имя канала — от 1 до 100 символов")
	}
	seen := map[string]bool{}
	var classes []string
	for _, c := range b.SubscribedClasses {
		if !knownClasses[c] {
			return errors.New("класс подписки — OPERATIONAL, GOVERNANCE или INFO")
		}
		if !seen[c] {
			seen[c] = true
			classes = append(classes, c)
		}
	}
	b.SubscribedClasses = classes
	if _, err := runtime.BuildNotifier(b.PluginType, b.Config); err != nil {
		return err
	}
	return nil
}

func hasCreds(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "{}"
}

func (s *Server) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	var body channelBody
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать канал: "+err.Error())
		return
	}
	if err := body.validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	keyring, err := s.Instance.Keyring()
	if err != nil {
		writeError(w, http.StatusLocked, err.Error())
		return
	}
	id := uuid.NewString()
	if err := s.recordIntent(r, intent.EntityChannel, id, intent.ActionCreate, intent.Channel{
		Name: body.Name, PluginType: body.PluginType, SubscribedClasses: body.SubscribedClasses,
		Config: body.Config, Disabled: body.Enabled != nil && !*body.Enabled,
	}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if hasCreds(body.Credentials) {
		if err := keyring.SaveSecret(r.Context(), crypto.ScopeChannel, id, body.Credentials); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.logf("роль %s: канал уведомлений %s «%s» (%s) заведён, подписка %v", roleOf(r.Context()), id, body.Name, body.PluginType, body.SubscribedClasses)
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

// handleUpdateChannel — имя, подписка, описание, вкл/выкл; вид канала не
// меняется. Секреты — отдельно (/access).
func (s *Server) handleUpdateChannel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var pluginType string
	err := s.DB.QueryRowContext(r.Context(),
		`SELECT plugin_type FROM R_NotificationChannels WHERE id = ?`, id).Scan(&pluginType)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "канал не найден")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var body channelBody
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать канал: "+err.Error())
		return
	}
	body.PluginType = pluginType
	if err := body.validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.recordIntent(r, intent.EntityChannel, id, intent.ActionUpdate, intent.Channel{
		Name: body.Name, PluginType: pluginType, SubscribedClasses: body.SubscribedClasses,
		Config: body.Config, Disabled: body.Enabled != nil && !*body.Enabled,
	}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("роль %s: канал %s изменён, подписка %v", roleOf(r.Context()), id, body.SubscribedClasses)
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

// handleChannelAccess — сменить секреты канала: пароль SMTP, токен бота.
func (s *Server) handleChannelAccess(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.channelExists(r.Context(), w, id) {
		return
	}
	var body struct {
		Credentials json.RawMessage `json:"credentials"`
	}
	if err := decodeBody(r, &body); err != nil || !hasCreds(body.Credentials) {
		writeError(w, http.StatusBadRequest, "нужны новые секреты канала")
		return
	}
	keyring, err := s.Instance.Keyring()
	if err != nil {
		writeError(w, http.StatusLocked, err.Error())
		return
	}
	if err := keyring.SaveSecret(r.Context(), crypto.ScopeChannel, id, body.Credentials); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("роль %s: секреты канала %s сменены", roleOf(r.Context()), id)
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

func (s *Server) handleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.channelExists(r.Context(), w, id) {
		return
	}
	keyring, err := s.Instance.Keyring()
	if err != nil {
		writeError(w, http.StatusLocked, err.Error())
		return
	}
	if err := s.recordIntent(r, intent.EntityChannel, id, intent.ActionDelete, nil); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := keyring.DeleteSecret(r.Context(), crypto.ScopeChannel, id); err != nil {
		s.logf("роль %s: канал %s удалён, но секреты не стёрты: %v", roleOf(r.Context()), id, err)
	}
	s.logf("роль %s: канал %s удалён", roleOf(r.Context()), id)
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "deleted": "true"})
}

// handleChannelProbe — проверочное сообщение до создания: ничего не
// сохраняется (v1.26). Ответ 200 и при неудаче; 400 — кривое описание.
func (s *Server) handleChannelProbe(w http.ResponseWriter, r *http.Request) {
	var body channelBody
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать канал: "+err.Error())
		return
	}
	plugin, err := runtime.BuildNotifier(body.PluginType, body.Config)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	err = sendTest(r.Context(), plugin, body.Credentials)
	s.logf("роль %s: проба канала %s: %s", roleOf(r.Context()), body.PluginType, okOr(errText(err)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": err == nil, "error": errText(err)})
}

// handleChannelTest — проверочное сообщение в заведённый канал.
func (s *Server) handleChannelTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.channelExists(r.Context(), w, id) {
		return
	}
	if _, err := s.Instance.Keyring(); err != nil {
		writeError(w, http.StatusLocked, err.Error())
		return
	}
	keyring, _ := s.Instance.Keyring()
	plugin, creds, err := runtime.Notifiers{DB: s.DB, Secrets: keyring}.Notifier(r.Context(), id)
	if err == nil {
		err = sendTest(r.Context(), plugin, creds)
	}
	s.logf("роль %s: проверка канала %s: %s", roleOf(r.Context()), id, okOr(errText(err)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": err == nil, "error": errText(err)})
}

func sendTest(ctx context.Context, plugin sdk.NotifierPlugin, creds []byte) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	host, _ := os.Hostname()
	return plugin.Send(ctx, core.TestMessage(host, time.Now()), creds)
}

func (s *Server) channelExists(ctx context.Context, w http.ResponseWriter, id string) bool {
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM R_NotificationChannels WHERE id = ?`, id).Scan(&n); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if n == 0 {
		writeError(w, http.StatusNotFound, "канал не найден")
		return false
	}
	return true
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
