package api

import (
	"context"
	"errors"
	"fmt"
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
	Status(ctx context.Context) ScanStatus
	// RunNow просит пройти сейчас, не дожидаясь периода (v1.24).
	RunNow(ctx context.Context) error
}

// ErrScanOff — сканер выключен: искать нечем или период «0».
var ErrScanOff = errors.New("сканер выключен: не задан ни один источник или период «0»")

// ScanStatus — что сканер ищет и чем кончился последний проход. Настройка —
// из журнала намерений (v1.24) или, пока её нет, из окружения службы.
type ScanStatus struct {
	Enabled   bool           `json:"enabled"`
	Every     string         `json:"every,omitempty"`
	Source    string         `json:"source"` // setting | env | none
	Providers []ScanProvider `json:"providers"`
	// Config — действующая настройка в виде формы (v1.24).
	Config intent.ScanSetting `json:"config"`
	// SrvInfoDefaults — где ищется реестр кластера, если пути не заданы.
	SrvInfoDefaults []string `json:"srvinfo_defaults"`
	Running         bool     `json:"running"`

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
	writeJSON(w, http.StatusOK, s.Scanner.Status(r.Context()))
}

// minScanEvery — чаще раза в минуту сканер ходить не должен: обход каталогов
// и чтение реестра — не бесплатные, а тик демона всё равно минутный.
const minScanEvery = time.Minute

// handleScanSettings — где и как часто искать базы (v1.24). Настройка идёт в
// журнал намерений и с этого момента главнее окружения службы.
func (s *Server) handleScanSettings(w http.ResponseWriter, r *http.Request) {
	var body intent.ScanSetting
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать настройку: "+err.Error())
		return
	}
	body.Every = strings.TrimSpace(body.Every)
	if body.Every != "0" {
		every, err := time.ParseDuration(body.Every)
		if err != nil || every <= 0 {
			writeError(w, http.StatusBadRequest, "период — длительность вида 15m или 1h; «0» — выключить")
			return
		}
		if every < minScanEvery {
			writeError(w, http.StatusBadRequest, "искать базы не чаще раза в минуту")
			return
		}
	}
	var err error
	if body.Dirs, err = cleanScanPaths(body.Dirs); err != nil {
		writeError(w, http.StatusBadRequest, "каталоги: "+err.Error())
		return
	}
	if body.SrvInfoPaths, err = cleanScanPaths(body.SrvInfoPaths); err != nil {
		writeError(w, http.StatusBadRequest, "каталог кластера: "+err.Error())
		return
	}
	if !body.SrvInfo {
		body.SrvInfoPaths = nil
	}
	// Кластерные пароли ras — в keyring (ScopeRas), а не в журнал намерений
	// (инв. 15: секреты в намерениях не живут). В настройке остаются адрес и
	// логин; пустой пароль значит «не трогать сохранённый».
	var keyring *crypto.Keyring
	for i := range body.Ras {
		body.Ras[i].Address = strings.TrimSpace(body.Ras[i].Address)
		if body.Ras[i].Password == "" {
			continue
		}
		if keyring == nil {
			keyring, err = s.Instance.Keyring()
			if err != nil {
				writeError(w, http.StatusLocked, err.Error())
				return
			}
		}
		if err = keyring.SaveSecret(r.Context(), crypto.ScopeRas, body.Ras[i].Address, []byte(body.Ras[i].Password)); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		body.Ras[i].Password = ""
	}
	if err := s.recordIntent(r, intent.EntityInstanceSetting, intent.SettingScan, intent.ActionUpdate, body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("роль %s: поиск баз — период %s, реестр кластера %v (%d путей), списки клиентов %v, каталогов %d",
		roleOf(r.Context()), body.Every, body.SrvInfo, len(body.SrvInfoPaths), body.V8i, len(body.Dirs))
	if s.Scanner == nil {
		writeJSON(w, http.StatusOK, body)
		return
	}
	writeJSON(w, http.StatusOK, s.Scanner.Status(r.Context()))
}

// cleanScanPaths — пути без пустых и повторов; только абсолютные и UNC:
// относительный путь у службы считался бы от её каталога, а не от того,
// что имел в виду оператор.
func cleanScanPaths(paths []string) ([]string, error) {
	const maxPaths = 50
	var out []string
	seen := map[string]bool{}
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		unc := strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//")
		drive := len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
		if !unc && !drive && !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("%q — не полный путь: нужен диск (D:\\Bases) или шара (\\\\nas\\1c)", p)
		}
		key := strings.ToLower(strings.TrimRight(strings.ReplaceAll(p, `\`, "/"), "/"))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, p)
	}
	if len(out) > maxPaths {
		return nil, fmt.Errorf("не больше %d путей", maxPaths)
	}
	return out, nil
}

// handleScanRun — «искать сейчас» (v1.24).
func (s *Server) handleScanRun(w http.ResponseWriter, r *http.Request) {
	if s.Scanner == nil {
		writeError(w, http.StatusServiceUnavailable, "сканер не запущен")
		return
	}
	switch err := s.Scanner.RunNow(r.Context()); {
	case err == nil:
		s.logf("роль %s: поиск баз по требованию", roleOf(r.Context()))
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "запрошен"})
	case errors.Is(err, ErrScanOff):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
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
