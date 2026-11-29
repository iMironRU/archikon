package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/pkg/sdk"
)

// spaceView — замер места и доступа к хранилищу (v1.13).
type spaceView struct {
	FreeBytes  *int64 `json:"free_bytes,omitempty"`
	TotalBytes *int64 `json:"total_bytes,omitempty"`
	// Unlimited — квота не задана: место для Архикона не меряется.
	Unlimited bool `json:"unlimited"`
	// Error — замер не удался: это и есть «нет доступа».
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// immutabilityView — что хранилище ответило про Object Lock (v1.36).
// Отличается от поля endpoint.lock_mode: там намерение оператора, здесь факт.
type immutabilityView struct {
	// Supported — Object Lock на бакете включён: запись с блокировкой пройдёт.
	Supported bool `json:"supported"`
	// Mode и Days — что стоит на бакете по умолчанию.
	Mode string `json:"mode,omitempty"`
	Days int    `json:"days,omitempty"`
	// Required — оператор просил блокировку в описании назначения.
	Required bool `json:"required"`
	// Reason — почему нет: словами для оператора (что включить и где).
	Reason    string    `json:"reason,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

func newSpaceView(checked time.Time, free, total sql.NullInt64, errText string) *spaceView {
	v := &spaceView{Error: errText, CheckedAt: checked.UTC()}
	switch {
	case errText != "":
	case free.Valid && total.Valid:
		v.FreeBytes, v.TotalBytes = &free.Int64, &total.Int64
	default:
		v.Unlimited = true
	}
	return v
}

// handleDestinationProbe — проба хранилища до создания (v1.21): то же
// описание, что у POST /destinations, но ничего не сохраняется — ни журнал,
// ни секреты. Без неё ошибка в пароле оставляла заведённое хранилище без
// доступа, которое потом не исправить. Ответ 200 и при неудаче; 400 —
// кривое описание, как у создания.
func (s *Server) handleDestinationProbe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PluginType  string          `json:"plugin_type"`
		Endpoint    json.RawMessage `json:"endpoint"`
		Credentials json.RawMessage `json:"credentials,omitempty"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать хранилище: "+err.Error())
		return
	}
	if err := runtime.ValidateEndpoint(body.PluginType, body.Endpoint); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()

	view := &spaceView{CheckedAt: time.Now().UTC()}
	out := map[string]any{"space": view}
	endpoint, hostKey, err := runtime.PinHostKey(ctx, body.PluginType, body.Endpoint)
	if err == nil {
		out["host_key"] = hostKey
		var storage sdk.StoragePlugin
		if storage, err = runtime.BuildStorage(body.PluginType, endpoint); err == nil {
			var free, total int64
			if free, total, err = storage.CheckQuota(ctx, body.Credentials); err == nil {
				if total > 0 {
					view.FreeBytes, view.TotalBytes = &free, &total
				} else {
					view.Unlimited = true
				}
			}
			// Просили блокировку — спрашиваем бакет, включён ли Object Lock, и
			// отказываем до создания: иначе первая же копия упадёт ночью, а
			// «immutable» окажется словом в описании.
			if err == nil && endpointWantsLock(string(endpoint)) {
				probe, perr := probeLock(ctx, storage, body.Credentials)
				out["immutability"] = probe
				if perr != nil {
					err = perr
				} else if !probe.Supported {
					err = errors.New("на бакете не включён Object Lock — первая же копия не сможет поставить блокировку. " +
						"Включите его при создании бакета (MinIO: `mc mb --with-lock`; S3: Object Lock при создании) " +
						"или заведите назначение без блокировки")
				}
			}
		}
	}
	if err != nil {
		view.Error = err.Error()
	}
	out["ok"] = err == nil
	s.logf("роль %s: проба хранилища %s: %s", roleOf(r.Context()), body.PluginType, okOr(view.Error))
	writeJSON(w, http.StatusOK, out)
}

// immutabilityFromReport переводит результат пробы в вид для ответа API.
// nil — назначение не умеет отвечать про Object Lock, и выдумывать нечего.
func immutabilityFromReport(rep core.SpaceReport) *immutabilityView {
	switch {
	case rep.Immutability != nil:
		return &immutabilityView{
			Supported: rep.Immutability.Supported, Mode: rep.Immutability.Mode,
			Days: rep.Immutability.Days, Reason: rep.Immutability.Reason, CheckedAt: rep.CheckedAt.UTC(),
		}
	case rep.ImmutabilityErr != "":
		return &immutabilityView{Reason: "проверить не удалось: " + rep.ImmutabilityErr, CheckedAt: rep.CheckedAt.UTC()}
	}
	return nil
}

// probeLock спрашивает хранилище про Object Lock, если оно умеет отвечать.
// Не умеет — считаем, что блокировки нет: обещать её без проверки нельзя.
func probeLock(ctx context.Context, storage sdk.StoragePlugin, creds []byte) (*immutabilityView, error) {
	view := &immutabilityView{Required: true, CheckedAt: time.Now().UTC()}
	prober, ok := storage.(sdk.ImmutabilityProber)
	if !ok {
		view.Reason = "этот тип хранилища не умеет подтверждать Object Lock"
		return view, nil
	}
	probe, err := prober.ProbeImmutability(ctx, creds)
	if err != nil {
		return view, err
	}
	view.Supported, view.Mode, view.Days, view.Reason = probe.Supported, probe.Mode, probe.Days, probe.Reason
	return view, nil
}

// handleDestinationCheck — «проверить доступ» (v1.13): замер места сейчас.
// Ответ 200 и при неудаче: провал проверки — результат, а не ошибка запроса.
func (s *Server) handleDestinationCheck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var exists int
	if err := s.DB.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM R_Destinations WHERE id = ?`, id).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if exists == 0 {
		writeError(w, http.StatusNotFound, "хранилище не найдено")
		return
	}

	rep := core.MeasureSpace(r.Context(), s.DB, s.Registry, id, time.Now())
	view := &spaceView{Unlimited: rep.Unlimited, Error: rep.Err, CheckedAt: rep.CheckedAt}
	if rep.Err == "" && !rep.Unlimited {
		view.FreeBytes, view.TotalBytes = &rep.Free, &rep.Total
	}
	// Ответ содержит и блокировку: «проверить доступ» — единственная кнопка,
	// которая переспрашивает хранилище, и оператор ждёт от неё обоих фактов.
	out := map[string]any{"ok": rep.Err == "", "space": view}
	if imm := immutabilityFromReport(rep); imm != nil {
		// «Требуется» — из описания назначения: карточка показывает расхождение
		// между тем, что просили, и тем, что бакет даёт.
		var endpoint string
		_ = s.DB.QueryRowContext(r.Context(),
			`SELECT connection_endpoint FROM R_Destinations WHERE id = ?`, id).Scan(&endpoint)
		imm.Required = endpointWantsLock(endpoint)
		out["immutability"] = imm
	}
	s.logf("роль %s: проверка доступа к хранилищу %s: %s", roleOf(r.Context()), id, okOr(rep.Err))
	writeJSON(w, http.StatusOK, out)
}

// handleSourceCheck — «проверить» (v1.13): probe стратегии с учёткой из
// секретов — то, с чего начинается задача, но без копии. Итог запоминается
// там же, куда пишет фоновая самопроверка (v1.18): база и её страница
// показывают последнюю проверку, чья бы она ни была.
func (s *Server) handleSourceCheck(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	rep, err := core.ProbeSource(r.Context(), s.DB, s.Methods, s.Connections, sourceID, time.Now())
	if errors.Is(err, core.ErrUnknownSource) {
		writeError(w, http.StatusNotFound, errSourceNotFound.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Проверка отвечает не только «получилось/нет», но и «куда стучались»:
	// в схеме «машина Архикона ≠ сервер приложений ≠ сервер СУБД» без этого
	// оператор не может отличить неверный адрес от закрытого порта (v1.33).
	var connDB, engine string
	if err := s.DB.QueryRowContext(r.Context(),
		`SELECT COALESCE(connection_db, ''), engine FROM R_Sources WHERE native_id = ?`, sourceID).Scan(&connDB, &engine); err != nil {
		s.logf("роль %s: проверка источника %s: подключение не прочитать: %v", roleOf(r.Context()), sourceID, err)
	}
	aliases, err := runtime.DBAliases(r.Context(), s.DB)
	if err != nil {
		s.logf("роль %s: алиасы СУБД не прочитать: %v", roleOf(r.Context()), err)
	}
	s.logf("роль %s: проверка источника %s: %s", roleOf(r.Context()), sourceID, rep.Status)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": rep.OK(), "status": rep.Status, "reasons": orEmptyList(rep.Reasons),
		"method": rep.Method, "checked_at": rep.CheckedAt,
		"db": dbViewOf(connDB, aliases, engine),
	})
}

// alertView — алерт с квитированием.
type alertView struct {
	// Title / Body — текст словами из ядра (AlertTitle/AlertBody). Тот же текст
	// уходит в каналы уведомлений и показывается в панели: клиентам незачем
	// держать свой словарь и расходиться с продуктом.
	Title      string          `json:"title"`
	Body       string          `json:"body,omitempty"`
	ID         string          `json:"id"`
	Class      string          `json:"class"`
	Type       string          `json:"type"`
	Severity   string          `json:"severity"`
	SourceRef  string          `json:"source_ref,omitempty"`
	SourceName string          `json:"source_name,omitempty"`
	Payload    json.RawMessage `json:"payload"`
	CreatedAt  time.Time       `json:"created_at"`
	// AckedAt / AckedBy — «увидел, занимаюсь» (v1.13). Governance квитируется,
	// но из списка не пропадает (инв. 26).
	AckedAt *time.Time `json:"acked_at,omitempty"`
	AckedBy string     `json:"acked_by,omitempty"`
}

// handleAlerts — алерты, новые первыми. Фильтры: class, severity, source_id,
// acked=true|false (v1.13).
func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var (
		where []string
		args  []any
	)
	for param, column := range map[string]string{"class": "a.alert_class", "severity": "a.severity", "source_id": "a.source_ref"} {
		if v := q.Get(param); v != "" {
			where = append(where, column+" = ?")
			args = append(args, v)
		}
	}
	switch q.Get("acked") {
	case "true":
		where = append(where, "k.alert_ref IS NOT NULL")
	case "false":
		where = append(where, "k.alert_ref IS NULL")
	case "":
	default:
		writeError(w, http.StatusBadRequest, "acked — true или false")
		return
	}

	query := `SELECT a.id, a.alert_class, a.alert_type, a.severity, COALESCE(a.source_ref, ''),
	                 COALESCE(src.name, ''), a.payload_json, a.created_at, k.acked_at, COALESCE(k.acked_by, '')
	            FROM D_Alerts a
	            LEFT JOIN R_Sources src ON src.native_id = a.source_ref
	            LEFT JOIN D_AlertAcks k ON k.alert_ref = a.id`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY a.created_at DESC LIMIT 200`

	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	out := []alertView{}
	for rows.Next() {
		var (
			item    alertView
			payload string
			acked   sql.NullTime
		)
		if err := rows.Scan(&item.ID, &item.Class, &item.Type, &item.Severity, &item.SourceRef,
			&item.SourceName, &payload, &item.CreatedAt, &acked, &item.AckedBy); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.Payload = json.RawMessage(payload)
		item.Title = core.AlertTitle(item.Type)
		item.Body = core.AlertBody(item.Type, decodePayload(payload))
		item.CreatedAt = item.CreatedAt.UTC()
		item.AckedAt = utcPtr(acked)
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// decodePayload — payload алерта в map для текста: битый JSON не должен ломать
// список алертов, поэтому ошибка разбора даёт пустую карту.
func decodePayload(raw string) map[string]any {
	if raw == "" {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil
	}
	return payload
}

// handleAlertAck — «увидел, занимаюсь» (v1.13): отдельный факт рядом с
// алертом. Повторное квитирование ничего не меняет.
func (s *Server) handleAlertAck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var exists int
	if err := s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM D_Alerts WHERE id = ?`, id).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if exists == 0 {
		writeError(w, http.StatusNotFound, "алерт не найден")
		return
	}
	actor := s.actorName(r.Context())
	if _, err := s.DB.ExecContext(r.Context(),
		`INSERT INTO D_AlertAcks (alert_ref, acked_by) VALUES (?, ?) ON CONFLICT(alert_ref) DO NOTHING`,
		id, actor); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("алерт %s квитирован: %s", id, actor)
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "acked_by": actor})
}

// handleAlertsAck — «подтвердить группу» (v1.39): одна причина даёт десятки
// алертов, и подтверждать их по одному — работа, которую оператор делает
// формально, не читая. Ответ — сколько подтверждено и сколько уже было.
func (s *Server) handleAlertsAck(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	// Предел — не из вредности: подтверждение идёт в одном запросе, и тысяча
	// идентификаторов означает «оператор нажал не ту кнопку».
	if len(body.IDs) == 0 {
		writeError(w, http.StatusBadRequest, "нет идентификаторов алертов")
		return
	}
	if len(body.IDs) > 500 {
		writeError(w, http.StatusBadRequest, "за один раз — не больше 500 алертов")
		return
	}
	actor := s.actorName(r.Context())
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback()
	acked := 0
	for _, id := range body.IDs {
		var exists int
		if err := tx.QueryRowContext(r.Context(),
			`SELECT COUNT(*) FROM D_Alerts WHERE id = ?`, id).Scan(&exists); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if exists == 0 {
			continue
		}
		res, err := tx.ExecContext(r.Context(),
			`INSERT INTO D_AlertAcks (alert_ref, acked_by) VALUES (?, ?) ON CONFLICT(alert_ref) DO NOTHING`,
			id, actor)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if n, _ := res.RowsAffected(); n > 0 {
			acked++
		}
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("подтверждено алертов: %d (%s)", acked, actor)
	writeJSON(w, http.StatusOK, map[string]any{"acked": acked, "acked_by": actor})
}

// actorName — кто действует, словами: имя выпущенного токена или переменная
// окружения. Для отметок, которые читают люди (квитирование).
func (s *Server) actorName(ctx context.Context) string {
	id := tokenOf(ctx)
	if role, ok := strings.CutPrefix(id, envTokenPrefix); ok {
		return "ARCHIKON_TOKEN_" + strings.ToUpper(role)
	}
	var name string
	if err := s.DB.QueryRowContext(ctx, `SELECT name FROM S_ApiTokens WHERE id = ?`, id).Scan(&name); err == nil {
		return name
	}
	return roleOf(ctx)
}

func okOr(errText string) string {
	if errText == "" {
		return "доступ есть"
	}
	return errText
}

func orEmptyList(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
