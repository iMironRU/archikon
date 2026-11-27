package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/archikon/archikon/internal/intent"
)

// Доступ к панели из сети (v1.48).
//
// По умолчанию Архикон слушает только себя: панель и API видны с самой машины.
// Но у заказчика рабочее место — не сервер, и «зайти с ноутбука» нужно часто.
// Поэтому доступ открывается осознанно и адресно:
//
//   - настройка инстанса `remote_access`: включён/выключен и список адресов
//     (IP или CIDR), которым можно;
//   - гейт в API: запрос не с локального адреса при выключенной настройке
//     получает 403 с объяснением, а не молчание сети;
//   - правило файрвола Windows (создаёт установщик или сама панель) — второй
//     слой: до сокета не дотянуться вовсе.
//
// Слушатель при этом должен быть не только на 127.0.0.1: иначе соединение не
// установится, сколько правил ни пиши. Установщик ставит `0.0.0.0:8787` и
// закрывает порт файрволом; панель сообщает, если нужен перезапуск службы.

// SettingRemoteAccess — ключ настройки в R_InstanceSettings.
const SettingRemoteAccess = "remote_access"

// RemoteAccess — кто и откуда может открыть панель.
type RemoteAccess struct {
	Enabled bool `json:"enabled"`
	// Allow — адреса и подсети. Пусто при включённом доступе значит «любой,
	// кого пустит файрвол»: так настраивают в большой сети с DHCP.
	Allow []string `json:"allow,omitempty"`
	// Listen — адрес, на котором слушает служба. Только чтение: меняется
	// установщиком, потому что требует перезапуска.
	Listen string `json:"listen,omitempty"`
	// RestartRequired — служба слушает только 127.0.0.1, включение не подействует
	// до перезапуска. Панель показывает это, а не делает вид, что всё готово.
	RestartRequired bool `json:"restart_required,omitempty"`
}

const remoteSettingsKey = "remote_access"

func loadRemoteAccess(ctx context.Context, db *sql.DB) (RemoteAccess, error) {
	var raw string
	err := db.QueryRowContext(ctx,
		`SELECT value FROM R_InstanceSettings WHERE key = ?`, remoteSettingsKey).Scan(&raw)
	if err == sql.ErrNoRows {
		return RemoteAccess{}, nil
	}
	if err != nil {
		return RemoteAccess{}, fmt.Errorf("прочитать настройку доступа к панели: %w", err)
	}
	var ra RemoteAccess
	if err := json.Unmarshal([]byte(raw), &ra); err != nil {
		return RemoteAccess{}, nil // испорченное значение — как «выключено»
	}
	return ra, nil
}

// allowIP проверяет адрес клиента по списку. Пустой список — пускать всех
// (границу держит файрвол); иначе только совпавшие.
func allowIP(allow []string, ip net.IP) bool {
	if len(allow) == 0 {
		return true
	}
	for _, entry := range allow {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			if _, netw, err := net.ParseCIDR(entry); err == nil && netw.Contains(ip) {
				return true
			}
			continue
		}
		if parsed := net.ParseIP(entry); parsed != nil && parsed.Equal(ip) {
			return true
		}
	}
	return false
}

// isLoopbackAddr — запрос пришёл с самой машины.
func isLoopbackAddr(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return false
	}
	return ip.IsLoopback()
}

// remoteGate закрывает API для сети, пока доступ не открыт явно.
//
// Локальные запросы проходят всегда: служба разговаривает сама с собой, и
// установщик, и проверки изнутри машины должны работать без настройки.
func (s *Server) remoteGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isLoopbackAddr(r.RemoteAddr) {
			next.ServeHTTP(w, r)
			return
		}
		ra, err := loadRemoteAccess(r.Context(), s.DB)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ip := net.ParseIP(strings.Trim(mustHost(r.RemoteAddr), "[]"))
		switch {
		case !ra.Enabled:
			s.logf("отказ: запрос с %s — удалённый доступ к панели выключен", r.RemoteAddr)
			writeError(w, http.StatusForbidden,
				"удалённый доступ к панели выключен: включите его в «Настройки → Доступ к панели» на самой машине")
			return
		case !allowIP(ra.Allow, ip):
			s.logf("отказ: запрос с %s — адреса нет в списке разрешённых", r.RemoteAddr)
			writeError(w, http.StatusForbidden,
				"адрес "+ip.String()+" не в списке разрешённых для панели Архикона")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func mustHost(remote string) string {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return remote
	}
	return host
}

// handleRemoteAccess — состояние и переключение доступа к панели.
func (s *Server) handleRemoteAccess(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method == http.MethodGet {
		ra, err := loadRemoteAccess(ctx, s.DB)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ra.Listen = s.ListenAddr
		ra.RestartRequired = ra.Enabled && s.listenIsLoopback()
		writeJSON(w, http.StatusOK, ra)
		return
	}

	var body struct {
		Enabled bool     `json:"enabled"`
		Allow   []string `json:"allow"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать настройку: "+err.Error())
		return
	}
	// Проверяем адреса до записи: опечатка в подсети иначе тихо закроет доступ
	// или откроет шире, чем задумано.
	for _, entry := range body.Allow {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			if _, _, err := net.ParseCIDR(entry); err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("«%s» — не подсеть: нужен вид 192.168.1.0/24", entry))
				return
			}
			continue
		}
		if net.ParseIP(entry) == nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("«%s» — не адрес: нужен вид 192.168.1.15", entry))
			return
		}
	}

	ra := RemoteAccess{Enabled: body.Enabled, Allow: body.Allow}
	raw, err := json.Marshal(ra)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.recordIntent(r, intent.EntityInstanceSetting, SettingRemoteAccess, intent.ActionUpdate,
		map[string]any{"enabled": ra.Enabled, "allow": ra.Allow}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO R_InstanceSettings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		remoteSettingsKey, string(raw)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Правило файрвола — второй слой. Ошибку не скрываем: без правила доступ
	// останется закрытым, и оператор должен это знать, а не гадать.
	fwErr := applyFirewall(ra)
	if fwErr != nil {
		s.logf("доступ к панели: правило файрвола не применено: %v", fwErr)
	}
	// Слушатель на 127.0.0.1 до сети не достаёт: без перевода службы на 0.0.0.0
	// включение было бы обещанием. Переводим и перезапускаем — служба вернётся
	// через несколько секунд, интерфейс подскажет, куда идти.
	restarted := false
	var rebindErr error
	if ra.Enabled && s.listenIsLoopback() {
		addr := "0.0.0.0:" + s.listenPort()
		if err := rebindListen(serviceNameWindows, addr); err != nil {
			rebindErr = err
			s.logf("доступ к панели: адрес службы не изменён: %v", err)
		} else {
			s.ListenAddr, restarted = addr, true
		}
	}
	ra.Listen = s.ListenAddr
	ra.RestartRequired = ra.Enabled && s.listenIsLoopback()
	s.logf("роль %s: доступ к панели %s, адреса: %v", roleOf(ctx), onOff(ra.Enabled), ra.Allow)
	out := map[string]any{"enabled": ra.Enabled, "allow": ra.Allow, "listen": ra.Listen,
		"restart_required": ra.RestartRequired, "restarted": restarted}
	if fwErr != nil {
		out["firewall_error"] = fwErr.Error()
	}
	if rebindErr != nil {
		// Оператору нужно знать, почему доступ не открылся: иначе он увидит
		// «включено» и не поймёт, что панель по-прежнему только локальная.
		out["listen_error"] = rebindErr.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

func onOff(v bool) string {
	if v {
		return "включён"
	}
	return "выключен"
}

// listenIsLoopback — служба слушает только себя: включение доступа из панели
// подействует лишь после перезапуска с другим адресом.
func (s *Server) listenIsLoopback() bool {
	if s.ListenAddr == "" {
		return true
	}
	host, _, err := net.SplitHostPort(s.ListenAddr)
	if err != nil {
		host = s.ListenAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip == nil || ip.IsLoopback()
}

// SeedRemoteAccess — начальное состояние доступа при первом старте (v1.48).
//
// Решение принимает установщик: он и выбирает адрес прослушивания. Если записи
// ещё нет, «открыто из сети» = «служба слушает не только себя», иначе панель
// показывала бы «выключено», а вход из сети при этом работал бы.
func (s *Server) SeedRemoteAccess(ctx context.Context) error {
	var exists int
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM R_InstanceSettings WHERE key = ?`, remoteSettingsKey).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}
	ra := RemoteAccess{Enabled: !s.listenIsLoopback()}
	raw, err := json.Marshal(ra)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx,
		`INSERT INTO R_InstanceSettings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO NOTHING`, remoteSettingsKey, string(raw))
	return err
}

// listenPort — порт панели: он не меняется, меняется только адрес.
func (s *Server) listenPort() string {
	if _, port, err := net.SplitHostPort(s.ListenAddr); err == nil && port != "" {
		return port
	}
	return "8787"
}

// serviceNameWindows — имя службы, которую ставит установщик.
const serviceNameWindows = "Archikon"
