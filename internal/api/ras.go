package api

import (
	"context"
	"net/http"
	"time"

	"github.com/archikon/archikon/internal/scan"
)

// handleRasProbe — содержимое ras-сервера без учётки: кластеры и краткий список
// баз. Нужно предпросмотру «Где искать базы», чтобы показать, что видно, и
// запросить учётку администратора кластера для полных параметров.
func (s *Server) handleRasProbe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Address string `json:"address"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать адрес: "+err.Error())
		return
	}
	if body.Address == "" {
		writeError(w, http.StatusBadRequest, "укажите адрес ras (host:1545)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	clusters, err := scan.ProbeRas(ctx, body.Address)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clusters": clusters})
}

// handleRasScan — найти ras-серверы в подсети: хосты с открытым TCP-портом 1545.
func (s *Server) handleRasScan(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Subnet string `json:"subnet"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать подсеть: "+err.Error())
		return
	}
	if body.Subnet == "" {
		writeError(w, http.StatusBadRequest, "укажите подсеть (CIDR, напр. 192.168.78.0/24)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	hosts, err := scan.ScanRasNetwork(ctx, body.Subnet)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hosts": hosts})
}
