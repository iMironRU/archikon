package api

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
)

// SelfBackup — исполнитель самобэкапа (живёт в демоне). Пусто — инстанс без
// него (RECOVERY, тесты).
type SelfBackup interface {
	Status(ctx context.Context) (SelfBackupStatus, error)
	// RunNow просит снять самобэкап сейчас, не дожидаясь периода.
	RunNow() error
}

// ErrSelfBackupOff — самобэкап не настроен: ни настройки, ни окружения.
var ErrSelfBackupOff = errors.New("самобэкап не настроен: не задано назначение")

// SelfBackupStatus — настройка самобэкапа, откуда она взялась, и что с ним.
type SelfBackupStatus struct {
	DestinationID string `json:"destination_id,omitempty"`
	Every         string `json:"every,omitempty"`
	// Source — откуда настройка: setting (журнал намерений), env (переменные
	// окружения службы) или none (самобэкап не настроен).
	Source string `json:"source"`

	LastAt      *time.Time `json:"last_at,omitempty"`
	LastKey     string     `json:"last_key,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	LastErrorAt *time.Time `json:"last_error_at,omitempty"`
	NextAt      *time.Time `json:"next_at,omitempty"`
	Running     bool       `json:"running"`

	// Stored — самые свежие самобэкапы в назначении: что реально лежит там,
	// откуда будут восстанавливать.
	Stored      []StoredSelfBackup `json:"stored"`
	StoredError string             `json:"stored_error,omitempty"`
}

// StoredSelfBackup — самобэкап, найденный в назначении.
type StoredSelfBackup struct {
	Key       string    `json:"key"`
	CreatedAt time.Time `json:"created_at"`
	SizeBytes int64     `json:"size_bytes"`
}

// minSelfBackupEvery — чаще бессмысленно: дамп целен, но не бесплатен, и
// каждый ложится в назначение рядом с предыдущими.
const minSelfBackupEvery = 15 * time.Minute

func (s *Server) handleSelfBackupStatus(w http.ResponseWriter, r *http.Request) {
	if s.SelfBackup == nil {
		writeError(w, http.StatusServiceUnavailable, "исполнитель самобэкапа не запущен")
		return
	}
	status, err := s.SelfBackup.Status(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// handleSelfBackupSettings задаёт назначение и период — намерением
// InstanceSetting (v1.11): переживает DR и попадает в git-экспорт. Пустое
// назначение — самобэкап выключен оператором осознанно.
func (s *Server) handleSelfBackupSettings(w http.ResponseWriter, r *http.Request) {
	var body intent.SelfBackupSetting
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать настройку: "+err.Error())
		return
	}
	body.DestinationID = strings.TrimSpace(body.DestinationID)
	if body.DestinationID != "" {
		every, err := time.ParseDuration(body.Every)
		if err != nil {
			writeError(w, http.StatusBadRequest, "период — длительность вида 6h или 24h")
			return
		}
		if every < minSelfBackupEvery {
			writeError(w, http.StatusBadRequest, "самобэкап не чаще раза в 15 минут")
			return
		}
		var n int
		if err := s.DB.QueryRowContext(r.Context(),
			`SELECT COUNT(*) FROM R_Destinations WHERE id = ?`, body.DestinationID).Scan(&n); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if n == 0 {
			writeError(w, http.StatusUnprocessableEntity, "назначение не найдено")
			return
		}
	}
	if err := s.recordIntent(r, intent.EntityInstanceSetting, intent.SettingSelfBackup, intent.ActionUpdate, body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("роль %s: самобэкап — назначение %q, период %s", roleOf(r.Context()), body.DestinationID, body.Every)
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) handleSelfBackupRun(w http.ResponseWriter, r *http.Request) {
	if s.SelfBackup == nil {
		writeError(w, http.StatusServiceUnavailable, "исполнитель самобэкапа не запущен")
		return
	}
	switch err := s.SelfBackup.RunNow(); {
	case err == nil:
		s.logf("роль %s: самобэкап по требованию", roleOf(r.Context()))
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "запущен"})
	case errors.Is(err, ErrSelfBackupOff):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// minPassphraseRunes — фраза открывает все копии инстанса; короткую
// подбирают, а KDF лишь замедляет перебор.
const minPassphraseRunes = 12

// handlePassphrase меняет passphrase (v1.11): все мастер-ключи
// перезаворачиваются под новый KEK, DEK и артефакты не трогаются.
//
// Сразу после смены — самобэкап: прежние открываются прежней фразой, и до
// первого нового DR без неё невозможен.
func (s *Server) handlePassphrase(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос")
		return
	}
	if utf8.RuneCountInString(body.New) < minPassphraseRunes {
		writeError(w, http.StatusBadRequest, "новая passphrase — не короче 12 символов")
		return
	}
	if body.New == body.Current {
		writeError(w, http.StatusBadRequest, "новая passphrase совпадает с текущей")
		return
	}
	keyring, err := s.Instance.Keyring()
	if err != nil {
		writeError(w, http.StatusLocked, err.Error())
		return
	}

	switch err := keyring.ChangePassphrase(r.Context(), body.Current, body.New, s.KDF); {
	case errors.Is(err, crypto.ErrWrongPassphrase):
		// 403, а не 401: токен верен, неверна фраза. 401 клиент понял бы как
		// «токен не годится» и выкинул бы оператора на вход.
		s.logf("роль %s: неудачная попытка сменить passphrase", roleOf(r.Context()))
		writeError(w, http.StatusForbidden, "текущая passphrase неверна")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("роль %s: passphrase сменена", roleOf(r.Context()))

	selfBackup := "не настроен — настройте и снимите самобэкап: прежние открываются прежней фразой"
	if s.SelfBackup != nil {
		if err := s.SelfBackup.RunNow(); err == nil {
			selfBackup = "запущен"
		} else if !errors.Is(err, ErrSelfBackupOff) {
			selfBackup = "не запустился: " + err.Error()
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status":     "сменена",
		"selfbackup": selfBackup,
		"reminder":   "смените ARCHIKON_PASSPHRASE у службы — иначе после перезапуска инстанс встанет в LOCKED и попросит фразу",
	})
}

// Scanner — сканер баз глазами оператора (v1.13). Пусто — не запущен.
type Scanner interface {
	Status() ScanStatus
}

// ScanStatus — что сканер ищет и чем кончился последний проход. Настройка —
// переменные окружения службы, экран показывает её только для чтения.
type ScanStatus struct {
	Enabled   bool           `json:"enabled"`
	Every     string         `json:"every,omitempty"`
	Source    string         `json:"source"` // env
	Providers []ScanProvider `json:"providers"`

	LastRunAt *time.Time   `json:"last_run_at,omitempty"`
	LastError string       `json:"last_error,omitempty"`
	LastFound *ScanSummary `json:"last_found,omitempty"`
	// Failures — поставщики, которые не отработали: слепое пятно, а не пустота.
	Failures map[string]string `json:"failures,omitempty"`
}

// ScanProvider — один источник обнаружения.
type ScanProvider struct {
	// Kind — dirs (обход каталогов за *.1CD), srvinfo (реестр кластера 1С),
	// v8i (клиентские списки баз).
	Kind  string   `json:"kind"`
	Paths []string `json:"paths,omitempty"`
	// Default — пути не заданы, берутся стандартные места.
	Default bool `json:"default,omitempty"`
}

// ScanSummary — итог прохода сканера.
type ScanSummary struct {
	Seen       int `json:"seen"`
	New        int `json:"new"`
	Copies     int `json:"copies"`
	Moves      int `json:"moves"`
	Overwrites int `json:"overwrites"`
	Questions  int `json:"questions"`
	Missing    int `json:"missing"`
}

func (s *Server) handleScanStatus(w http.ResponseWriter, r *http.Request) {
	if s.Scanner == nil {
		writeError(w, http.StatusServiceUnavailable, "сканер не запущен")
		return
	}
	writeJSON(w, http.StatusOK, s.Scanner.Status())
}

// handleMe — кто пришёл и куда (v1.14): шапке нужны имя машины инстанса,
// роль и имя токена. Сам токен не отдаётся.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	host, _ := os.Hostname()
	writeJSON(w, http.StatusOK, map[string]string{
		"instance":   host,
		"role":       roleOf(r.Context()),
		"token_name": s.actorName(r.Context()),
		"mode":       s.Instance.Mode(),
		"version":    s.version(),
	})
}
