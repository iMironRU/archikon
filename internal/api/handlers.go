package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/scan"
	"github.com/archikon/archikon/internal/throttle"
	"github.com/archikon/archikon/pkg/sdk"
)

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"mode": s.Instance.Mode()})
}

func (s *Server) handleUnlock(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Passphrase string `json:"passphrase"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос")
		return
	}
	if body.Passphrase == "" {
		writeError(w, http.StatusBadRequest, "passphrase не указана")
		return
	}

	switch err := s.Instance.Unlock(r.Context(), body.Passphrase); {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]string{"mode": s.Instance.Mode()})
	case errors.Is(err, crypto.ErrWrongPassphrase):
		// Текст один и тот же для любой неудачи разворачивания: подсказывать,
		// «фраза верная, но ключей нет», значит помогать подбору.
		s.logf("неудачная попытка разблокировки")
		writeError(w, http.StatusUnauthorized, "неверная passphrase")
	case errors.Is(err, crypto.ErrNoMasterKey):
		writeError(w, http.StatusConflict, "инстанс чистый: нужен мастер DR, а не passphrase")
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) handleSources(w http.ResponseWriter, r *http.Request) {
	// Активность — до основного запроса: соединение с базой одно
	// (store.Open), и вложенный запрос при открытом курсоре встал бы навсегда.
	act, err := s.loadActivity(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	query := `SELECT native_id, name, source_type, engine, role, status,
	                 normalized_coordinate, data_category,
	                 COALESCE(active_policy_id, ''), COALESCE(active_policy_version, 0),
	                 COALESCE(method_settings, ''),
	                 EXISTS(SELECT 1 FROM S_Secrets k
	                         WHERE k.scope = 'DB_BACKUP_USER' AND k.owner_ref = R_Sources.native_id)
	            FROM R_Sources`
	var args []any
	if status := r.URL.Query().Get("status"); status != "" {
		query += ` WHERE status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY name`

	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	type source struct {
		NativeID      string `json:"native_id"`
		Name          string `json:"name"`
		Type          string `json:"type"`
		Engine        string `json:"engine"`
		Role          string `json:"role"`
		Status        string `json:"status"`
		Coordinate    string `json:"coordinate"`
		DataCategory  string `json:"data_category"`
		PolicyID      string `json:"policy_id,omitempty"`
		PolicyVersion int    `json:"policy_version,omitempty"`
		// Настройки метода (без секретов) и факт наличия учётки бэкапа —
		// саму учётку API не отдаёт никогда.
		MethodSettings json.RawMessage `json:"method_settings,omitempty"`
		HasCredentials bool            `json:"has_credentials"`

		// Что происходит с источником (v1.9): ночью это первое, что нужно
		// оператору, — когда была последняя копия и когда следующая.
		LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
		NextRunAt     *time.Time `json:"next_run_at,omitempty"`
		LastTask      *taskView  `json:"last_task,omitempty"`
		Queued        bool       `json:"queued"`
	}

	out := []source{}
	for rows.Next() {
		var (
			item     source
			settings string
		)
		if err := rows.Scan(&item.NativeID, &item.Name, &item.Type, &item.Engine,
			&item.Role, &item.Status, &item.Coordinate, &item.DataCategory,
			&item.PolicyID, &item.PolicyVersion, &settings, &item.HasCredentials); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if settings != "" {
			item.MethodSettings = json.RawMessage(settings)
		}
		if at, ok := act.LastSuccessAt[item.NativeID]; ok {
			item.LastSuccessAt = &at
		}
		if at, ok := act.NextRunAt[item.NativeID]; ok {
			item.NextRunAt = &at
		}
		if task, ok := act.LastTask[item.NativeID]; ok {
			item.LastTask = &task
		}
		_, item.Queued = act.Queued[item.NativeID]
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// handlePendingDecisions — счётчик и очередь вопросов, а не поток алертов:
// «похоже на копию» в виде уведомлений утопило бы дежурного (§11.4).
func (s *Server) handlePendingDecisions(w http.ResponseWriter, r *http.Request) {
	pending, err := core.PendingDecisions(r.Context(), s.DB)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count": len(pending),
		"items": pending,
	})
}

func (s *Server) handleRecognition(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Decision      string `json:"decision"`
		PolicyID      string `json:"active_policy_id,omitempty"`
		PolicyVersion int    `json:"active_policy_version,omitempty"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос")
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

	// Политика — desired-поле: меняется намерением в той же транзакции, что и
	// решение (v1.9). Настройки метода переносятся как были: событие несёт
	// desired-состояние целиком (v1.3).
	desired := source.Desired
	method := ""
	switch body.Decision {
	case core.DecisionAdoptAsFork:
		// Политика при усыновлении необязательна: форк — самостоятельная база,
		// и взять её под защиту можно и позже. Но если названа — проверяется
		// так же, как при «взять под защиту» (§8.5).
		if body.PolicyID != "" || body.PolicyVersion != 0 {
			var status int
			method, status, err = s.assignablePolicy(r.Context(), source.Engine, body.PolicyID, body.PolicyVersion)
			if err != nil {
				writeError(w, status, err.Error())
				return
			}
			policyID, policyVersion := body.PolicyID, body.PolicyVersion
			desired.ActivePolicyID, desired.ActivePolicyVersion = &policyID, &policyVersion
		}
	case core.DecisionReject, core.DecisionKeepParked:
		// Копию не бэкапим по определению: была политика — снимается.
		desired.ActivePolicyID, desired.ActivePolicyVersion = nil, nil
	}

	var withTx func(*sql.Tx) error
	if !samePolicy(source.Desired, desired) {
		withTx = func(tx *sql.Tx) error {
			raw, err := json.Marshal(desired)
			if err != nil {
				return fmt.Errorf("сериализовать намерение: %w", err)
			}
			_, err = intent.RecordTx(r.Context(), tx, intent.Event{
				EntityType: intent.EntitySourceDesired,
				EntityID:   sourceID,
				Action:     intent.ActionUpdate,
				Payload:    raw,
			})
			return err
		}
	}

	err = core.Decide(r.Context(), s.DB, sourceID, body.Decision, withTx)
	switch {
	case err == nil:
		s.logf("роль %s: источник %s → %s", roleOf(r.Context()), sourceID, body.Decision)
		out := map[string]any{"decision": body.Decision}
		if desired.ActivePolicyID != nil && body.Decision == core.DecisionAdoptAsFork {
			out["policy_id"], out["policy_version"], out["method"] =
				*desired.ActivePolicyID, *desired.ActivePolicyVersion, method
		}
		writeJSON(w, http.StatusOK, out)
	case errors.Is(err, core.ErrUnknownDecision):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, core.ErrNoPendingCase):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// samePolicy — совпадает ли назначенная версия политики.
func samePolicy(a, b intent.SourceDesired) bool {
	if (a.ActivePolicyID == nil) != (b.ActivePolicyID == nil) {
		return false
	}
	if a.ActivePolicyID == nil {
		return true
	}
	return *a.ActivePolicyID == *b.ActivePolicyID &&
		*a.ActivePolicyVersion == *b.ActivePolicyVersion
}

func (s *Server) handlePolicies(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT id, version, name, is_active, cron_schedule, timezone, method_class,
		        retention_preset, naming_template, destinations_json
		   FROM R_Policies ORDER BY id, version`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	type policy struct {
		ID             string          `json:"id"`
		Version        int             `json:"version"`
		Name           string          `json:"name"`
		Active         bool            `json:"active"`
		Cron           string          `json:"cron_schedule"`
		Timezone       string          `json:"timezone"`
		MethodClass    string          `json:"method_class"`
		Retention      string          `json:"retention_preset"`
		NamingTemplate string          `json:"naming_template"`
		Destinations   json.RawMessage `json:"destinations"`
	}

	out := []policy{}
	for rows.Next() {
		var (
			item   policy
			active int
			dests  string
		)
		if err := rows.Scan(&item.ID, &item.Version, &item.Name, &active, &item.Cron,
			&item.Timezone, &item.MethodClass, &item.Retention, &item.NamingTemplate, &dests); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.Active = active == 1
		item.Destinations = json.RawMessage(dests)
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

	body := map[string]any{"version": version, "affected_points_count": affected}
	if affected > 0 {
		body["warning"] = fmt.Sprintf(
			"новая схема — для будущих копий; %d существующих точек доживут по прежней", affected)
	}
	writeJSON(w, http.StatusCreated, body)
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

func (s *Server) handleDestinations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT id, name, plugin_type, connection_endpoint, COALESCE(throttle_bps, 0), COALESCE(throttle_schedule, '')
		   FROM R_Destinations ORDER BY name`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	type destination struct {
		ID         string          `json:"id"`
		Name       string          `json:"name"`
		PluginType string          `json:"plugin_type"`
		Endpoint   json.RawMessage `json:"endpoint"`
		// ThrottleBPS — обычное ограничение скорости, бит/с; 0 — без ограничения.
		ThrottleBPS int64 `json:"throttle_bps"`
		// ThrottleSchedule — окна расписания скорости поверх обычного (v1.7).
		ThrottleSchedule json.RawMessage `json:"throttle_schedule,omitempty"`
		// ThrottleNowBPS — что действует прямо сейчас: оператору не нужно
		// вычислять окна в уме.
		ThrottleNowBPS int64 `json:"throttle_now_bps"`
	}

	out := []destination{}
	for rows.Next() {
		var (
			item     destination
			endpoint string
			schedule string
		)
		if err := rows.Scan(&item.ID, &item.Name, &item.PluginType, &endpoint, &item.ThrottleBPS, &schedule); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.Endpoint = json.RawMessage(endpoint)
		settings := throttle.Settings{DefaultBPS: item.ThrottleBPS}
		if schedule != "" {
			item.ThrottleSchedule = json.RawMessage(schedule)
			// Не разобралось — «сейчас» покажем по обычному ограничению; задачам
			// реестр в этом случае откажет громко.
			settings.Schedule, _ = throttle.ParseSchedule([]byte(schedule))
		}
		item.ThrottleNowBPS = settings.BitsAt(time.Now())
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreateDestination заводит назначение и, отдельно от него, креды.
//
// Разделение принципиальное: описание назначения уходит в журнал намерений и
// оттуда в git-экспорт и самобэкап, а креды ложатся в S_Secrets под мастер-ключ
// и не покидают инстанс в открытом виде.
func (s *Server) handleCreateDestination(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string          `json:"name"`
		PluginType  string          `json:"plugin_type"`
		Endpoint    json.RawMessage `json:"endpoint"`
		Credentials json.RawMessage `json:"credentials,omitempty"`
		ThrottleBPS int64           `json:"throttle_bps,omitempty"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать назначение: "+err.Error())
		return
	}
	throttle, err := throttleValue(body.ThrottleBPS)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	id := uuid.NewString()
	if err := s.recordIntent(r, intent.EntityDestination, id, intent.ActionCreate, intent.Destination{
		Name:        body.Name,
		PluginType:  body.PluginType,
		Endpoint:    body.Endpoint,
		ThrottleBPS: throttle,
	}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if len(body.Credentials) > 0 {
		keyring, err := s.Instance.Keyring()
		if err != nil {
			writeError(w, http.StatusLocked, err.Error())
			return
		}
		if err := keyring.SaveSecret(r.Context(), crypto.ScopeDestination, id, body.Credentials); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	s.Registry.Invalidate(id)
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

// handleCatalog отдаёт витрину: что можно восстановить прямо сейчас (§10.1).
func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	query := `SELECT id, source_ref, class_type, artifact_key, artifact_size,
	                 trust_status, artifact_state, restorable, created_at, last_deep_verify_at
	            FROM V_Catalog`
	if r.URL.Query().Get("restorable") == "true" {
		query += ` WHERE restorable = 1`
	}
	query += ` ORDER BY created_at DESC LIMIT 200`

	rows, err := s.DB.QueryContext(r.Context(), query)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	type point struct {
		ID          string `json:"id"`
		SourceRef   string `json:"source_ref"`
		Class       string `json:"class"`
		Key         string `json:"artifact_key"`
		Size        int64  `json:"size_bytes"`
		TrustStatus string `json:"trust_status"`
		State       string `json:"artifact_state"`
		Restorable  bool   `json:"restorable"`
		CreatedAt   string `json:"created_at"`
		// LastDeepVerifyAt — когда точку последний раз проверяли восстановлением.
		LastDeepVerifyAt *time.Time `json:"last_deep_verify_at,omitempty"`
	}

	out := []point{}
	for rows.Next() {
		var (
			item       point
			restorable int
			verified   sql.NullTime
		)
		if err := rows.Scan(&item.ID, &item.SourceRef, &item.Class, &item.Key, &item.Size,
			&item.TrustStatus, &item.State, &restorable, &item.CreatedAt, &verified); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if verified.Valid {
			at := verified.Time.UTC()
			item.LastDeepVerifyAt = &at
		}
		item.Restorable = restorable == 1
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PointID          string `json:"point_id"`
		TargetCoordinate string `json:"target_coordinate"`
		TargetDatabase   string `json:"target_database"`
		ReplacementMode  string `json:"replacement_mode"`
		IdempotencyKey   string `json:"idempotency_key"`
		LineageBefore    string `json:"lineage_before,omitempty"`
		SourceStillAlive *bool  `json:"source_still_alive,omitempty"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	if body.PointID == "" || body.IdempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "нужны point_id и idempotency_key")
		return
	}

	// Недостающее достраиваем из того, что знает сам инстанс, — а не из
	// догадок клиента.
	var (
		sourceType, sourceStatus, engine string
		connDB                           sql.NullString
	)
	err := s.DB.QueryRowContext(r.Context(),
		`SELECT s.source_type, s.status, s.engine, s.connection_db FROM R_RecoveryPoints p
		   JOIN R_Sources s ON s.native_id = p.source_ref WHERE p.id = ?`, body.PointID).Scan(&sourceType, &sourceStatus, &engine, &connDB)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "точка не найдена")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if body.TargetCoordinate == "" {
		// Координату цели нормализует тот же код, что и сканер, иначе сравнение
		// «та же координата» врало бы (инв. 11). У файловой базы координата —
		// её каталог; у клиент-серверной — тот же сервер СУБД, что у источника,
		// и имя целевой базы (восстановление идёт на сервер источника).
		switch {
		case sourceType == scan.KindFile:
			body.TargetCoordinate, _ = scan.NormalizePath(body.TargetDatabase)
		case connDB.Valid:
			var observed struct {
				Server string `json:"server"`
			}
			if err := json.Unmarshal([]byte(connDB.String), &observed); err != nil || observed.Server == "" {
				writeError(w, http.StatusBadRequest, "нужна target_coordinate: адрес СУБД источника неизвестен")
				return
			}
			body.TargetCoordinate = scan.NormalizeDB(engine, observed.Server, body.TargetDatabase)
		default:
			writeError(w, http.StatusBadRequest, "нужна target_coordinate")
			return
		}
	}
	if body.SourceStillAlive == nil {
		// «Живой» = не поглощён (мастер §15): пропавшая и деградировавшая база
		// тоже живы. Именно это отличает форк (оригинал работает дальше) от
		// переезда.
		alive := sourceStatus != "ABSORBED"
		body.SourceStillAlive = &alive
	}
	// Затирание не должно случаться по умолчанию: режим указывается явно.
	if body.ReplacementMode == "" {
		body.ReplacementMode = sdk.ModeSafeNewInstance
	}

	keyring, err := s.Instance.Keyring()
	if err != nil {
		writeError(w, http.StatusLocked, err.Error())
		return
	}

	restorer := &core.Restorer{
		DB: s.DB,
		// Восстановление — без ограничения скорости назначения (v1.6): при
		// аварии важна скорость, а не бережность к каналу.
		Destinations: s.Registry.Unthrottled(),
		Keys:         keyring,
		Methods:      s.Methods,
		Connections:  s.Connections,
		StagingDir:   s.StagingDir,
	}

	s.logf("роль %s: восстановление точки %s в %s (%s)",
		roleOf(r.Context()), body.PointID, body.TargetCoordinate, body.ReplacementMode)

	res, err := restorer.Run(r.Context(), core.RestoreRequest{
		PointID:          body.PointID,
		Initiator:        roleOf(r.Context()),
		TargetCoordinate: body.TargetCoordinate,
		TargetDatabase:   body.TargetDatabase,
		ReplacementMode:  body.ReplacementMode,
		IdempotencyKey:   body.IdempotencyKey,
		LineageBefore:    body.LineageBefore,
		SourceStillAlive: *body.SourceStillAlive,
	})
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, map[string]string{
			"restore_id":      res.RestoreID,
			"recognized_type": res.RecognizedType,
		})
	case errors.Is(err, core.ErrNotRestorable):
		// 412: точка есть, но обещать восстановление из неё нельзя.
		writeError(w, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, core.ErrOverwriteNotAllowed), errors.Is(err, core.ErrDuplicateRestore):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	query := `SELECT id, alert_class, alert_type, severity,
	                 COALESCE(source_ref,''), payload_json, created_at
	            FROM D_Alerts`
	var args []any
	if class := r.URL.Query().Get("class"); class != "" {
		query += ` WHERE alert_class = ?`
		args = append(args, class)
	}
	query += ` ORDER BY created_at DESC LIMIT 200`

	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	type alert struct {
		ID        string          `json:"id"`
		Class     string          `json:"class"`
		Type      string          `json:"type"`
		Severity  string          `json:"severity"`
		SourceRef string          `json:"source_ref,omitempty"`
		Payload   json.RawMessage `json:"payload"`
		CreatedAt string          `json:"created_at"`
	}

	out := []alert{}
	for rows.Next() {
		var (
			item    alert
			payload string
		)
		if err := rows.Scan(&item.ID, &item.Class, &item.Type, &item.Severity,
			&item.SourceRef, &payload, &item.CreatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.Payload = json.RawMessage(payload)
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// recordIntent пишет намерение: правится оно, а не проекция (§13.1).
func (s *Server) recordIntent(r *http.Request, entityType, entityID, action string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("сериализовать намерение: %w", err)
	}
	_, err = intent.New(s.DB).Record(r.Context(), intent.Event{
		EntityType: entityType,
		EntityID:   entityID,
		Action:     action,
		Payload:    raw,
	})
	return err
}
