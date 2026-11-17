package api

import (
	"net/http"
	"sort"
	"strings"

	"github.com/archikon/archikon/internal/intent"
	"github.com/archikon/archikon/internal/onec"
	"github.com/archikon/archikon/internal/runtime"
)

// dbAliasesView — «Связь с СУБД» (v1.33): алиасы адресов и то, каким из них
// оператор пользуется.
type dbAliasesView struct {
	Aliases map[string]string `json:"aliases"`
	Source  string            `json:"source"` // setting | none
}

// handleDBAliases — чтение настройки алиасов СУБД.
func (s *Server) handleDBAliases(w http.ResponseWriter, r *http.Request) {
	raw, err := runtime.DBAliases(r.Context(), s.DB)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	view := dbAliasesView{Aliases: map[string]string{}, Source: "none"}
	if strings.TrimSpace(raw) != "" {
		aliases, err := runtime.ParseAliases(raw)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		view.Aliases = aliases
		view.Source = "setting"
	}
	writeJSON(w, http.StatusOK, view)
}

// handleDBAliasesUpdate — запись алиасов намерением InstanceSetting.
//
// Алиас — единственный источник, который знает сеть клиента: 1С отдаёт имя,
// которое из сегмента Архикона не резолвится, и без алиаса база честно падает
// «нет соединения». Поэтому настройка главнее всех правил резолвера (v1.33).
func (s *Server) handleDBAliasesUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Aliases map[string]string `json:"aliases"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать настройку: "+err.Error())
		return
	}
	clean := map[string]string{}
	for name, target := range body.Aliases {
		name = strings.ToLower(strings.TrimSpace(name))
		target = strings.TrimSpace(target)
		if name == "" && target == "" {
			continue
		}
		if name == "" {
			writeError(w, http.StatusBadRequest, "у алиаса должно быть имя — как его пишет 1С")
			return
		}
		if target == "" {
			// Пустой адрес — это удаление алиаса, а не «ходить некуда».
			continue
		}
		if strings.ContainsAny(target, " \t") && !strings.Contains(strings.ToLower(target), "port=") {
			writeError(w, http.StatusBadRequest, "адрес алиаса — host или host:порт, без пробелов")
			return
		}
		clean[name] = target
	}
	// Ключи в нижнем регистре: 1С пишет имена как попало, а сравнение в
	// резолвере регистронезависимое. Отдаём отсортированными — так настройку
	// удобно читать глазами и сравнивать в тестах.
	names := make([]string, 0, len(clean))
	for name := range clean {
		names = append(names, name)
	}
	sort.Strings(names)
	ordered := make(map[string]string, len(clean))
	for _, name := range names {
		ordered[name] = clean[name]
	}

	if err := s.recordIntent(r, intent.EntityInstanceSetting, intent.SettingDBAliases, intent.ActionUpdate,
		map[string]any{"aliases": ordered}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("роль %s: алиасы СУБД — %d шт.", roleOf(r.Context()), len(ordered))
	writeJSON(w, http.StatusOK, dbAliasesView{Aliases: ordered, Source: "setting"})
}

// dbView — то, что видит оператор о подключении к СУБД этой базы.
type dbView struct {
	runtime.Resolution
	// Problem — почему адрес не годится, если он не годится: без этого
	// «нет соединения» не отвечает на вопрос «а куда ты стучался».
	Problem string `json:"problem,omitempty"`
}

// dbViewOf собирает описание подключения для источника.
func dbViewOf(connDB, aliases, engine string) *dbView {
	if strings.TrimSpace(connDB) == "" {
		return nil
	}
	res, err := runtime.ResolveDB(connDB, aliases, engine)
	if err != nil {
		return &dbView{Problem: err.Error()}
	}
	if res.Resolved == "" {
		return nil
	}
	view := &dbView{Resolution: res}
	if res.Kind == runtime.ResolutionAsIs && isLocalDBAddress(res.Resolved) {
		view.Problem = "адрес локальный для сервера приложений, но хост реестра неизвестен: " +
			"задайте алиас в «Настройки → Связь с СУБД»"
	}
	return view
}

// isLocalDBAddress — адрес означает «эта же машина» для того, кто его записал.
// Формы разные: `host\instance,port` у MSSQL и `host port=5433` у PostgreSQL.
func isLocalDBAddress(server string) bool {
	if strings.Contains(strings.ToLower(server), "port=") {
		host, _ := onec.SplitPGServer(server)
		return onec.IsLoopbackHost(host)
	}
	host, _, _ := onec.SplitDBServer(server)
	return onec.IsLoopbackHost(host)
}
