package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/internal/scan"
	"github.com/archikon/archikon/internal/throttle"
	"github.com/archikon/archikon/pkg/sdk"
)

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	// Версия — для установщика: убедиться, что после обновления поднялась новая (v1.17).
	writeJSON(w, http.StatusOK, map[string]string{"mode": s.Instance.Mode(), "version": s.version()})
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

	query := `SELECT s.native_id, s.name, s.source_type, s.engine, s.role, s.status,
	                 s.normalized_coordinate, s.data_category,
	                 COALESCE(s.active_policy_id, ''), COALESCE(s.active_policy_version, 0),
	                 COALESCE(s.method_settings, ''),
	                 EXISTS(SELECT 1 FROM S_Secrets k
	                         WHERE k.scope = 'DB_BACKUP_USER' AND k.owner_ref = s.native_id),
	                 rd.status, COALESCE(rd.method, ''), COALESCE(rd.reasons_json, '[]'), rd.checked_at,
	                 COALESCE(s.connection_db, ''),
	                 COALESCE(s.config_name, ''), COALESCE(s.config_version, ''),
	                 COALESCE(s.config_checked_at, ''), COALESCE(s.config_incomplete, 0)
	            FROM R_Sources s
	            LEFT JOIN S_SourceReadiness rd ON rd.source_ref = s.native_id`
	var args []any
	if status := r.URL.Query().Get("status"); status != "" {
		query += ` WHERE s.status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY s.name`

	// Алиасы читаем один раз на запрос: их видит каждая база.
	aliases, err := runtime.DBAliases(r.Context(), s.DB)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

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
		// SizeBytes — размер файловой базы (файл 1Cv8.1CD) на момент ответа.
		// Для клиент-серверных пусто: размер живёт в СУБД, и узнавать его надо
		// у неё, а не догадкой по каталогу.
		SizeBytes int64 `json:"size_bytes,omitempty"`
		// Configuration — что за конфигурация в файловой базе (v1.37).
		// Пусто у клиент-серверных и там, где помощник её не прочитал.
		Configuration *configurationView `json:"configuration,omitempty"`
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

		// Readiness — последняя самопроверка (v1.18): сможет ли Архикон
		// снять копию, не дожидаясь ночной задачи.
		Readiness *readinessView `json:"readiness,omitempty"`

		// DB — где Архикон видит СУБД этой базы и почему именно там (v1.33).
		DB *dbView `json:"db,omitempty"`
	}

	out := []source{}
	for rows.Next() {
		var (
			item     source
			settings string
			rdStatus sql.NullString
			rdMethod string
			rdWhy    string
			rdAt     sql.NullTime
			connDB   string
			// Конфигурация файловой базы (v1.37): читается помощником при скане.
			cfgName, cfgVersion string
			cfgChecked          string
			cfgIncomplete       int
		)
		if err := rows.Scan(&item.NativeID, &item.Name, &item.Type, &item.Engine,
			&item.Role, &item.Status, &item.Coordinate, &item.DataCategory,
			&item.PolicyID, &item.PolicyVersion, &settings, &item.HasCredentials,
			&rdStatus, &rdMethod, &rdWhy, &rdAt, &connDB,
			&cfgName, &cfgVersion, &cfgChecked, &cfgIncomplete); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if settings != "" {
			item.MethodSettings = json.RawMessage(settings)
		}
		if item.Type == scan.KindFile {
			item.SizeBytes = fileBaseSize(item.Coordinate)
		}
		// Конфигурацию показываем, только когда её прочитали: пустая строка
		// «проверяли, в базе нет» тоже имеет смысл — тогда остаётся время.
		if cfgName != "" || cfgChecked != "" {
			item.Configuration = &configurationView{
				Name: cfgName, Version: cfgVersion, CheckedAt: cfgChecked, Incomplete: cfgIncomplete != 0,
			}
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
		item.DB = dbViewOf(connDB, aliases, item.Engine)
		if rdStatus.Valid {
			item.Readiness = &readinessView{Status: rdStatus.String, OK: rdStatus.String == sdk.ProbeOK,
				Method: rdMethod, Reasons: []string{}, CheckedAt: utcPtr(rdAt)}
			_ = json.Unmarshal([]byte(rdWhy), &item.Readiness.Reasons)
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// readinessView — итог самопроверки базы (v1.18).
type readinessView struct {
	Status    string     `json:"status"`
	OK        bool       `json:"ok"`
	Method    string     `json:"method,omitempty"`
	Reasons   []string   `json:"reasons"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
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

func (s *Server) handleDestinations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT d.id, d.name, d.plugin_type, d.connection_endpoint, COALESCE(d.throttle_bps, 0),
		        COALESCE(d.throttle_schedule, ''),
		        sp.checked_at, sp.free_bytes, sp.total_bytes, COALESCE(sp.error, ''),
		        COALESCE(sp.immutable, 0), COALESCE(sp.immutable_mode, ''),
		        COALESCE(sp.immutable_days, 0), COALESCE(sp.immutable_reason, '')
		   FROM R_Destinations d
		   LEFT JOIN S_DestinationSpace sp ON sp.destination_ref = d.id
		  ORDER BY d.name`)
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
		// Space — последний замер места и доступа (v1.13); нет — ещё не мерили.
		Space *spaceView `json:"space,omitempty"`
		// Immutability — включён ли на бакете Object Lock (v1.36). Пусто — не
		// проверяли или назначение не умеет: верить описанию назначения нельзя.
		Immutability *immutabilityView `json:"immutability,omitempty"`
	}

	out := []destination{}
	for rows.Next() {
		var (
			item     destination
			endpoint string
			schedule string
		)
		var (
			checked     sql.NullTime
			free, total sql.NullInt64
			spaceErr    string
			immutable   int
			immMode     string
			immDays     int
			immReason   string
		)
		if err := rows.Scan(&item.ID, &item.Name, &item.PluginType, &endpoint, &item.ThrottleBPS, &schedule,
			&checked, &free, &total, &spaceErr, &immutable, &immMode, &immDays, &immReason); err != nil {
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
		if checked.Valid {
			item.Space = newSpaceView(checked.Time, free, total, spaceErr)
			item.Immutability = &immutabilityView{
				Supported: immutable == 1, Mode: immMode, Days: immDays,
				Reason: immReason, CheckedAt: checked.Time.UTC(),
				Required: endpointWantsLock(endpoint),
			}
		}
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
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" {
		writeError(w, http.StatusBadRequest, "назовите хранилище — по имени его узнают в политиках")
		return
	}
	// Описание проверяется сразу, а не первой ночной копией (v1.20).
	if err := runtime.ValidateEndpoint(body.PluginType, body.Endpoint); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// SFTP: ключ сервера запоминается при создании (доверие при первом
	// подключении) — дальше подмена сервера будет отказом, а не утечкой.
	endpoint, hostKey, err := runtime.PinHostKey(r.Context(), body.PluginType, body.Endpoint)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	body.Endpoint = endpoint

	// Блокировку обещают только после проверки (v1.36): спрашиваем бакет, включён
	// ли Object Lock, и отказываем до создания. Иначе «immutable» — это слово в
	// описании, а первая же копия упадёт ночью на записи с retention.
	if endpointWantsLock(string(endpoint)) {
		storage, berr := runtime.BuildStorage(body.PluginType, endpoint)
		if berr != nil {
			writeError(w, http.StatusBadRequest, berr.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		probe, perr := probeLock(ctx, storage, body.Credentials)
		cancel()
		switch {
		case perr != nil:
			writeError(w, http.StatusBadGateway, "спросить хранилище про Object Lock: "+perr.Error())
			return
		case !probe.Supported:
			writeError(w, http.StatusBadRequest, "на бакете не включён Object Lock — блокировку поставить некуда. "+
				"Включите его при создании бакета (MinIO: `mc mb --with-lock`; S3: Object Lock при создании) "+
				"или заведите назначение без блокировки")
			return
		}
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
	out := map[string]string{"id": id}
	if hostKey != "" {
		out["host_key"] = hostKey
	}
	writeJSON(w, http.StatusCreated, out)
}

// handleCatalog отдаёт витрину: что можно восстановить прямо сейчас (§10.1).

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

	// Без исполнителя фоновых задач документ завёлся бы и навсегда остался
	// «идёт»: отказ до проверок (v1.12).
	if s.Jobs == nil {
		writeError(w, http.StatusServiceUnavailable, errNoJobs.Error())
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
		Progress:     s.Progress,
	}

	s.logf("роль %s: восстановление точки %s в %s (%s)",
		roleOf(r.Context()), body.PointID, body.TargetCoordinate, body.ReplacementMode)

	// Проверки и документ — синхронно: отказ (точка не проверена, затирание не
	// заявлено) оператор должен увидеть сразу. Само восстановление — в фоне,
	// на жизни демона, а не запроса: многочасовую базу HTTP-запрос не дождётся
	// (v1.12).
	prepared, err := restorer.Prepare(r.Context(), core.RestoreRequest{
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
		initiator := roleOf(r.Context())
		s.Jobs.Background(func(ctx context.Context) {
			res, err := restorer.Execute(ctx, prepared)
			if err != nil {
				s.logf("восстановление %s (%s): %v", prepared.ID, initiator, err)
				return
			}
			s.logf("восстановление %s завершено: %s", prepared.ID, res.RecognizedType)
		})
		writeJSON(w, http.StatusAccepted, map[string]string{
			"restore_id": prepared.ID,
			"status":     "RUNNING",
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

// recordIntent пишет намерение: правится оно, а не проекция (§13.1).
func (s *Server) recordIntent(r *http.Request, entityType, entityID, action string, payload any) error {
	return s.recordIntentCtx(r.Context(), entityType, entityID, action, payload)
}

// recordIntentCtx — то же для кода, у которого на руках только контекст
// (массовый приём, v1.34): намерение одно и то же, независимо от обвязки.
func (s *Server) recordIntentCtx(ctx context.Context, entityType, entityID, action string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("сериализовать намерение: %w", err)
	}
	_, err = intent.New(s.DB).Record(ctx, intent.Event{
		EntityType: entityType,
		EntityID:   entityID,
		Action:     action,
		Payload:    raw,
	})
	return err
}

// endpointWantsLock — просит ли описание назначения блокировку (lock_mode).
// Читаем только этот флаг: остальное описание разбирает плагин.
func endpointWantsLock(endpoint string) bool {
	var cfg struct {
		LockMode string `json:"lock_mode"`
	}
	if json.Unmarshal([]byte(endpoint), &cfg) != nil {
		return false
	}
	return cfg.LockMode != ""
}

// configurationView — конфигурация файловой базы глазами помощника.
// CheckedAt пустое — конфигурацию ещё не читали.
type configurationView struct {
	Name      string `json:"name,omitempty"`
	Version   string `json:"version,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
	// Incomplete — в базе незавершённое обновление конфигурации: копию снять
	// можно, но оператор должен знать, что восстанавливает промежуточное
	// состояние.
	Incomplete bool `json:"update_incomplete,omitempty"`
}

// Label — «Имя версия» для подписи в интерфейсе.
func (c *configurationView) Label() string {
	if c == nil || c.Name == "" {
		return ""
	}
	if c.Version == "" {
		return c.Name
	}
	return c.Name + " " + c.Version
}

// fileBaseSize — размер файла 1Cv8.1CD в каталоге базы. Ошибка чтения — не
// повод ломать список: размер просто не показывается.
func fileBaseSize(dir string) int64 {
	if dir == "" {
		return 0
	}
	info, err := os.Stat(filepath.Join(dir, scan.DatabaseFile))
	if err != nil {
		return 0
	}
	return info.Size()
}
