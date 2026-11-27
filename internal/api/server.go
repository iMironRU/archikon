package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/archikon/archikon/internal/core"
	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/runtime"
	"github.com/archikon/archikon/internal/updates"
)

// Роли локального RBAC (§12.4). Кросс-инстансной авторизации нет.
const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
)

// Server — локальный API одного инстанса.
type Server struct {
	DB          *sql.DB
	Instance    *Instance
	Registry    *runtime.Registry
	Methods     core.MethodResolver
	Connections core.ConnectionResolver
	StagingDir  string

	// Jobs — задачи по требованию: «снять сейчас», «проверить сейчас» (v1.9).
	Jobs Jobs

	// Progress — ход идущих копий и восстановлений (v1.12). Общий с ядром.
	Progress *core.Progress

	// SelfBackup — исполнитель самобэкапа: статус и «сделать сейчас» (v1.11).
	SelfBackup SelfBackup

	// Scanner — сканер баз: настройка и последний проход (v1.13).
	Scanner Scanner

	// Updates — канал обновлений (v1.35): только сведения, без скачивания.
	Updates *updates.Checker

	// Version — версия сборки (v1.17): /state и /me, установщику и интерфейсу.
	Version string

	// DataDir — каталог состояния: там же лежит запечатанная фраза для
	// авторазблокировки (v1.49).
	DataDir string

	// ListenAddr — адрес, который служба слушает (v1.48). Нужен панели, чтобы
	// честно сказать «нужен перезапуск», а не обещать доступ, которого нет.
	ListenAddr string

	// KDF — параметры вывода KEK при смене passphrase. Пусто — боевые
	// (crypto.DefaultKDF); тесты ставят дешёвые.
	KDF crypto.KDFParams

	// Tokens — токен → роль. Заводятся снаружи (конфиг инстанса).
	Tokens map[string]string

	// WebUI — обработчик встроенного PWA. Пусто → API без интерфейса.
	WebUI http.Handler

	// Log — куда писать отказы авторизации; аудит пишется на исполнителе (инв. 29).
	Log *log.Logger

	// Когда токену последний раз отмечали last_used_at (v1.11).
	tokenMu sync.Mutex
	touched map[string]time.Time
}

// Handler собирает маршруты.
//
// Порядок обёрток важен: сначала выясняем, кто пришёл, и лишь потом — можно ли
// сейчас вообще работать. Иначе анонимный запрос к заблокированному инстансу
// получил бы 423 вместо 401 и узнал бы о нём больше, чем следует.
func (s *Server) Handler() http.Handler {
	// Начальное состояние доступа к панели — из адреса прослушивания (v1.48):
	// установщик уже решил, открывать ли панель для сети.
	if err := s.SeedRemoteAccess(context.Background()); err != nil {
		s.logf("доступ к панели: начальное состояние не записано: %v", err)
	}
	mux := http.NewServeMux()

	// Доступны всегда: без них не выйти из LOCKED и не понять, что происходит.
	mux.HandleFunc("GET /api/v1/state", s.handleState)
	mux.HandleFunc("POST /api/v1/auth/unlock", s.handleUnlock)

	// DR: открыты в RECOVERY (сами обработчики проверяют режим).
	mux.HandleFunc("POST /api/v1/recovery/bootstrap", s.handleBootstrap)
	mux.HandleFunc("POST /api/v1/recovery/restore", s.handleRecoveryRestore)
	mux.HandleFunc("POST /api/v1/recovery/initialize", s.handleRecoveryInitialize)

	mux.HandleFunc("GET /api/v1/me", s.handleMe)
	mux.HandleFunc("GET /api/v1/sources", s.handleSources)
	mux.HandleFunc("GET /api/v1/sources/pending-decisions", s.handlePendingDecisions)
	mux.HandleFunc("POST /api/v1/sources/protect", s.handleProtectBatch)
	mux.HandleFunc("POST /api/v1/sources/{id}/recognition", s.handleRecognition)
	// Переезд файловой базы: подсказка и осознанная перепривязка (v1.42).
	mux.HandleFunc("GET /api/v1/sources/{id}/move-candidates", s.handleMoveCandidates)
	mux.HandleFunc("POST /api/v1/sources/{id}/rebind", s.handleRebind)
	mux.HandleFunc("PUT /api/v1/sources/{id}/protection", s.handleProtect)
	mux.HandleFunc("DELETE /api/v1/sources/{id}/protection", s.handleUnprotect)
	mux.HandleFunc("PUT /api/v1/sources/{id}/method-settings", s.handleMethodSettings)
	mux.HandleFunc("PUT /api/v1/sources/{id}/credentials", s.handleSourceCredentials)
	mux.HandleFunc("POST /api/v1/sources/{id}/backup", s.handleBackupNow)
	mux.HandleFunc("POST /api/v1/sources/{id}/check", s.handleSourceCheck)

	mux.HandleFunc("GET /api/v1/policies", s.handlePolicies)
	mux.HandleFunc("POST /api/v1/policies", s.handleCreatePolicy)
	mux.HandleFunc("POST /api/v1/policies/{id}/versions", s.handlePolicyVersion)

	mux.HandleFunc("GET /api/v1/channels", s.handleChannels)
	mux.HandleFunc("POST /api/v1/channels", s.handleCreateChannel)
	mux.HandleFunc("POST /api/v1/channels/probe", s.handleChannelProbe)
	mux.HandleFunc("PUT /api/v1/channels/{id}", s.handleUpdateChannel)
	mux.HandleFunc("PUT /api/v1/channels/{id}/access", s.handleChannelAccess)
	mux.HandleFunc("DELETE /api/v1/channels/{id}", s.handleDeleteChannel)
	mux.HandleFunc("POST /api/v1/channels/{id}/test", s.handleChannelTest)
	mux.HandleFunc("GET /api/v1/destinations", s.handleDestinations)
	mux.HandleFunc("POST /api/v1/destinations", s.handleCreateDestination)
	mux.HandleFunc("POST /api/v1/destinations/probe", s.handleDestinationProbe)
	mux.HandleFunc("PUT /api/v1/destinations/{id}/throttle", s.handleDestinationThrottle)
	mux.HandleFunc("PUT /api/v1/destinations/{id}/quota", s.handleDestinationQuota)
	mux.HandleFunc("PUT /api/v1/destinations/{id}/name", s.handleDestinationRename)
	mux.HandleFunc("PUT /api/v1/destinations/{id}/access", s.handleDestinationAccess)
	mux.HandleFunc("DELETE /api/v1/destinations/{id}", s.handleDeleteDestination)
	mux.HandleFunc("POST /api/v1/destinations/{id}/check", s.handleDestinationCheck)

	mux.HandleFunc("GET /api/v1/catalog", s.handleCatalog)
	mux.HandleFunc("POST /api/v1/points/{id}/verify", s.handleVerifyNow)
	mux.HandleFunc("PUT /api/v1/points/{id}/pin", s.handlePointPin)
	mux.HandleFunc("GET /api/v1/tasks", s.handleTasks)
	mux.HandleFunc("POST /api/v1/restores", s.handleRestore)
	mux.HandleFunc("GET /api/v1/restores", s.handleRestores)
	mux.HandleFunc("GET /api/v1/restores/{id}", s.handleRestoreStatus)
	mux.HandleFunc("GET /api/v1/alerts", s.handleAlerts)
	mux.HandleFunc("POST /api/v1/alerts/{id}/ack", s.handleAlertAck)
	mux.HandleFunc("POST /api/v1/alerts/ack", s.handleAlertsAck)

	mux.HandleFunc("GET /api/v1/settings/selfbackup", s.handleSelfBackupStatus)
	mux.HandleFunc("PUT /api/v1/settings/selfbackup", s.handleSelfBackupSettings)
	mux.HandleFunc("POST /api/v1/settings/selfbackup/run", s.handleSelfBackupRun)
	mux.HandleFunc("GET /api/v1/settings/scan", s.handleScanStatus)
	mux.HandleFunc("PUT /api/v1/settings/scan", s.handleScanSettings)
	mux.HandleFunc("GET /api/v1/updates", s.handleUpdates)
	mux.HandleFunc("POST /api/v1/updates/check", s.handleUpdatesCheck)
	mux.HandleFunc("PUT /api/v1/settings/updates", s.handleUpdatesSettings)
	mux.HandleFunc("GET /api/v1/settings/db-aliases", s.handleDBAliases)
	mux.HandleFunc("PUT /api/v1/settings/db-aliases", s.handleDBAliasesUpdate)
	mux.HandleFunc("POST /api/v1/settings/scan/run", s.handleScanRun)
	mux.HandleFunc("POST /api/v1/scan/ras-probe", s.handleRasProbe)
	mux.HandleFunc("POST /api/v1/scan/ras-scan", s.handleRasScan)
	mux.HandleFunc("PUT /api/v1/instance/passphrase", s.handlePassphrase)
	mux.HandleFunc("GET /api/v1/tokens", s.handleTokens)
	// Порог «давно нет копии» (v1.49).
	mux.HandleFunc("GET /api/v1/settings/rpo", s.handleRPO)
	mux.HandleFunc("PUT /api/v1/settings/rpo", s.handleRPO)

	// Авторазблокировка службы (v1.49).
	mux.HandleFunc("GET /api/v1/settings/auto-unlock", s.handleAutoUnlock)
	mux.HandleFunc("PUT /api/v1/settings/auto-unlock", s.handleAutoUnlock)

	// Доступ к панели из сети (v1.48).
	mux.HandleFunc("GET /api/v1/settings/remote", s.handleRemoteAccess)
	mux.HandleFunc("PUT /api/v1/settings/remote", s.handleRemoteAccess)

	mux.HandleFunc("POST /api/v1/tokens", s.handleCreateToken)
	mux.HandleFunc("DELETE /api/v1/tokens/{id}", s.handleRevokeToken)

	// remoteGate — раньше авторизации: сетевой клиент при выключенном доступе
	// получает «выключено», а не подсказку про токены.
	apiHandler := s.remoteGate(s.recoveryGate(s.authenticate(s.gate(mux))))

	// PWA-оболочка отдаётся вне контура авторизации и гейта: это статика, с
	// которой пользователь как раз и вводит passphrase/токен. Данные она берёт
	// через /api, где авторизация и режим уже проверяются.
	root := http.NewServeMux()
	root.Handle("/api/", apiHandler)
	if s.WebUI != nil {
		root.Handle("/", s.WebUI)
	}
	return root
}

// alwaysOpen — пути, доступные в любом режиме.
func alwaysOpen(path string) bool {
	return path == "/api/v1/state" ||
		path == "/api/v1/auth/unlock" ||
		strings.HasPrefix(path, "/api/v1/recovery/")
}

// gate закрывает API, пока ключи не развёрнуты: 423 Locked (§6.2 design-doc).
// Отдавать каталог или список источников заблокированному инстансу нельзя —
// он их попросту не может прочитать осмысленно.
func (s *Server) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if alwaysOpen(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if mode := s.Instance.Mode(); mode != ModeNormal {
			writeError(w, http.StatusLocked, "инстанс в режиме "+mode)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// recoveryGate — на чистом инстансе (RECOVERY) токенов нет вовсе: всё, кроме
// /state и /recovery/*, — честное 423 до проверки токена, а не 401 (§12.3,
// v1.19). На LOCKED порядок прежний: анониму — 401, заблокированность тоже
// сведения.
func (s *Server) recoveryGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Instance.Mode() == ModeRecovery && !alwaysOpen(r.URL.Path) {
			writeError(w, http.StatusLocked, "инстанс в режиме "+ModeRecovery)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type roleKey struct{}

// authenticate сопоставляет токен с ролью. Токен viewer'а даёт только чтение:
// разделение ролей — часть модели, а не украшение (§12.4).
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Режим инстанса — не секрет: без него клиент не знает, что показывать.
		if r.URL.Path == "/api/v1/state" {
			next.ServeHTTP(w, r)
			return
		}
		// DR идёт на чистом инстансе, где токенов ещё нет: их выдаёт настроенное
		// состояние, а его как раз и восстанавливают. Режим RECOVERY — сам по
		// себе достаточное ограничение, и обработчики его проверяют.
		if strings.HasPrefix(r.URL.Path, "/api/v1/recovery/") && s.Instance.Mode() == ModeRecovery {
			next.ServeHTTP(w, r.WithContext(withRole(r.Context(), RoleOperator)))
			return
		}

		// Токен — из окружения или выпущенный оператором (v1.11).
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" {
			writeError(w, http.StatusUnauthorized, "нужен токен доступа")
			return
		}
		identity, ok, err := s.resolveToken(r.Context(), token)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok {
			writeError(w, http.StatusUnauthorized, "нужен токен доступа")
			return
		}
		role := identity.Role
		if r.Method != http.MethodGet && role != RoleOperator {
			s.logf("отказ: роль %s пыталась выполнить %s %s", role, r.Method, r.URL.Path)
			writeError(w, http.StatusForbidden, "роль "+role+" не может изменять состояние")
			return
		}

		next.ServeHTTP(w, r.WithContext(withToken(withRole(r.Context(), role), identity.ID)))
	})
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log.Printf(format, args...)
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// errBrokenText — тело не в UTF-8 или уже несёт «�» вместо букв (v1.16).
// encoding/json молча заменяет неверные байты на U+FFFD, и имя сохранилось бы
// вопросиками навсегда: журнал намерений forward-only.
var errBrokenText = errors.New("в запросе испорченные символы: тело должно быть в UTF-8")

// maxBody — тело запроса больше не бывает: это настройки, а не файлы.
const maxBody = 1 << 20

func decodeBody(r *http.Request, target any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		return err
	}
	// «�» приходит и готовым символом, и JSON-экранированием \ufffd.
	if !utf8.Valid(raw) || bytes.ContainsRune(raw, utf8.RuneError) ||
		bytes.Contains(bytes.ToLower(raw), []byte(`\ufffd`)) {
		return errBrokenText
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	// Опечатка в имени поля не должна тихо превращаться в значение по
	// умолчанию: настройка защиты — не то место, где угадывают.
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

// version — версия сборки; без неё — «dev» (запуск из исходников).
func (s *Server) version() string {
	if s.Version == "" {
		return "dev"
	}
	return s.Version
}
