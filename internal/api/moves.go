package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/archikon/archikon/internal/scan"
)

// moveCandidate — другая база, которая может оказаться этой же, но переехавшей.
//
// Совпадение отпечатка (конфигурация, версия, формат) — это подсказка, а не
// доказательство: две базы одной конфигурации существуют сплошь и рядом.
// Поэтому решает человек, а Архикон только показывает кандидатов и разницу
// размеров, по которой видно, «та же это база или соседняя».
type moveCandidate struct {
	SourceID      string `json:"source_id"`
	Name          string `json:"name"`
	Coordinate    string `json:"coordinate"`
	Status        string `json:"status"`
	Role          string `json:"role,omitempty"`
	Configuration string `json:"configuration,omitempty"`
	SizeBytes     int64  `json:"size_bytes,omitempty"`
	SizeDelta     int64  `json:"size_delta,omitempty"`
	LastScanAt    string `json:"last_scan_at,omitempty"`
}

// handleMoveCandidates — «эта пропавшая база не переехала ли сюда?» (v1.42).
func (s *Server) handleMoveCandidates(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var (
		kind, config, version, format, coordinate string
		size                                      int64
	)
	err := s.DB.QueryRowContext(r.Context(),
		`SELECT source_type, COALESCE(config_name,''), COALESCE(config_version,''),
		        COALESCE(config_format,''), normalized_coordinate
		   FROM R_Sources WHERE native_id = ?`, id).
		Scan(&kind, &config, &version, &format, &coordinate)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, "источник не найден")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Отпечатка нет — сравнивать нечего: без конфигурации любая файловая база
	// похожа на любую другую.
	if kind != scan.KindFile || config == "" {
		writeJSON(w, http.StatusOK, []moveCandidate{})
		return
	}
	if coordinate != "" {
		size = fileBaseSize(coordinate)
	}

	// Кандидаты — в том числе PARKED: увидев ту же конфигурацию по другому
	// пути, скан считает базу копией и откладывает. Именно такие записи чаще
	// всего и оказываются переехавшей базой.
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT native_id, name, normalized_coordinate, status, COALESCE(role,''),
		        COALESCE(config_name,'') || CASE WHEN COALESCE(config_version,'') = '' THEN ''
		                                        ELSE ' ' || config_version END
		   FROM R_Sources
		  WHERE source_type = ? AND native_id <> ?
		    AND status <> 'LOST'
		    AND COALESCE(config_name,'') = ?
		    AND COALESCE(config_version,'') = ?
		    AND COALESCE(config_format,'') = ?`,
		scan.KindFile, id, config, version, format)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	out := []moveCandidate{}
	for rows.Next() {
		var c moveCandidate
		if err := rows.Scan(&c.SourceID, &c.Name, &c.Coordinate, &c.Status, &c.Role, &c.Configuration); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		c.SizeBytes = fileBaseSize(c.Coordinate)
		if size > 0 && c.SizeBytes > 0 {
			c.SizeDelta = c.SizeBytes - size
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRebind — оператор подтвердил: «это та же база, она переехала».
//
// Координата источника меняется осознанно и один раз: старая координата
// привязывается к этому же источнику, копии и история остаются его, а дубль,
// который завёл скан, уходит в PARKED — из списков он исчезает, но не
// удаляется (удалять источники Архикон не умеет намеренно).
func (s *Server) handleRebind(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		TargetID string `json:"target_id"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}
	if body.TargetID == "" || body.TargetID == id {
		writeError(w, http.StatusBadRequest, "нужен target_id другой базы")
		return
	}

	var (
		oldCoord, oldName, oldKind                  string
		newCoord, newName, newKind, newForm         string
		oldConfig, oldVersion, oldFormat, newConfig string
		newVersion, newFormat                       string
	)
	err := s.DB.QueryRowContext(r.Context(),
		`SELECT normalized_coordinate, name, source_type, COALESCE(config_name,''),
		        COALESCE(config_version,''), COALESCE(config_format,'')
		   FROM R_Sources WHERE native_id = ?`, id).
		Scan(&oldCoord, &oldName, &oldKind, &oldConfig, &oldVersion, &oldFormat)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, "источник не найден")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	err = s.DB.QueryRowContext(r.Context(),
		`SELECT normalized_coordinate, name, source_type, COALESCE(coordinate_form,''), COALESCE(config_name,''),
		        COALESCE(config_version,''), COALESCE(config_format,'')
		   FROM R_Sources WHERE native_id = ?`, body.TargetID).
		Scan(&newCoord, &newName, &newKind, &newForm, &newConfig, &newVersion, &newFormat)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, "база-кандидат не найдена")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Склеивать можно только то, что действительно похоже: разные конфигурации
	// или версии — это разные базы, и «связать» их значит потерять одну.
	if oldKind != newKind || oldConfig != newConfig || oldVersion != newVersion || oldFormat != newFormat {
		writeError(w, http.StatusConflict, "базы не совпадают по конфигурации: связывать нельзя")
		return
	}

	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(r.Context(),
		`UPDATE R_Sources
		    SET normalized_coordinate = ?, coordinate_form = ?, status = 'OK',
		        last_scan_at = CURRENT_TIMESTAMP
		  WHERE native_id = ?`, newCoord, newForm, id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Прежняя координата остаётся привязанной к этому источнику: если базу
	// вернут на место, это будет та же база, а не новая.
	for _, coord := range []string{oldCoord, newCoord} {
		if _, err := tx.ExecContext(r.Context(),
			`INSERT INTO S_CoordinateBindings (normalized_coordinate, native_id, confirmed_by_operator)
			 VALUES (?,?,1) ON CONFLICT(normalized_coordinate) DO UPDATE SET native_id = excluded.native_id`,
			coord, id); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	// Дубль уходит в PARKED: в списках его больше нет, история сохранена.
	if _, err := tx.ExecContext(r.Context(),
		`UPDATE R_Sources SET status = 'PARKED' WHERE native_id = ?`, body.TargetID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	payload, _ := json.Marshal(map[string]any{
		"координата": newCoord,
		"прежняя":    oldCoord,
		"слита_с":    newName,
		"инициатор":  s.actorName(r.Context()),
	})
	if err := s.raiseAlert(r, "COORDINATE_CHANGED", "OPERATIONAL", "MEDIUM", id, payload); err != nil {
		s.logf("переезд %s → %s: алерт не записан: %v", oldName, newCoord, err)
	}
	s.logf("источник %s перепривязан: %s → %s (дубль %s в PARKED)", oldName, oldCoord, newCoord, newName)
	writeJSON(w, http.StatusOK, map[string]any{"source_id": id, "coordinate": newCoord, "parked": body.TargetID})
}

// raiseAlert — короткая запись алерта из API: журнал событий, которые делает
// оператор и которые потом читают другие.
func (s *Server) raiseAlert(r *http.Request, typ, class, severity, sourceID string, payload []byte) error {
	_, err := s.DB.ExecContext(r.Context(),
		`INSERT INTO D_Alerts (id, alert_class, alert_type, severity, source_ref, payload_json)
		 VALUES (?,?,?,?,?,?)`,
		uuid.NewString(), class, typ, severity, sourceID, string(payload))
	if err != nil {
		return fmt.Errorf("записать алерт %s: %w", typ, err)
	}
	return nil
}
