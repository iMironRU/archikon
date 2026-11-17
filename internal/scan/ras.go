package scan

import (
	"context"
	"fmt"

	rclient "github.com/khorevaa/ras-client"
)

// RasProvider опрашивает кластер 1С через сервер администрирования (ras, порт 1545).
//
// Это удалённый путь обнаружения: он не требует доступа к каталогу srvinfo и
// работает откуда угодно, где открыт порт 1545 — в том числе с Linux/Mac и к
// Linux-серверам 1С, где WinRM и UNC-шары отсутствуют (решение 17.11.2026:
// ras — приоритет, шара srvinfo — запасная).
//
// Полные параметры баз (db-name, db-server, тип СУБД) ras отдаёт только под
// учёткой администратора кластера 1С. Без учётки виден лишь краткий список
// (имя + uuid) — его показывает предпросмотр, а не сканер: без db-name/db-server
// координату не собрать, поэтому кандидатов без учётки нет.
type RasProvider struct {
	// Address — адрес сервера ras в виде "host:1545".
	Address string
	// ClusterUser, ClusterPassword — учётка администратора кластера 1С.
	// Пусто — только краткий список, кандидатов не будет.
	ClusterUser     string
	ClusterPassword string
}

func (p *RasProvider) Name() string { return ProviderRas }

func (p *RasProvider) Discover(ctx context.Context) ([]Candidate, error) {
	client := rclient.NewClient(p.Address)
	defer client.Close()

	clusters, err := client.GetClusters(ctx)
	if err != nil {
		return nil, fmt.Errorf("ras %s: кластеры: %w", p.Address, err)
	}

	var found []Candidate
	for _, cl := range clusters {
		if err := ctx.Err(); err != nil {
			return found, err
		}
		if p.ClusterUser != "" {
			client.AuthenticateCluster(cl.UUID, p.ClusterUser, p.ClusterPassword)
		}
		infobases, err := client.GetClusterInfobases(ctx, cl.UUID)
		if err != nil {
			return nil, fmt.Errorf("ras %s: базы кластера %s: %w", p.Address, cl.Name, err)
		}
		for _, ib := range infobases {
			if err := ctx.Err(); err != nil {
				return found, err
			}
			if p.ClusterUser == "" {
				// Без учётки полных параметров нет — база остаётся в предпросмотре,
				// а не становится кандидатом.
				continue
			}
			info, err := client.GetInfobaseInfo(ctx, cl.UUID, ib.UUID)
			if err != nil {
				// Нет прав на базу — параметры недоступны; пропускаем молча.
				continue
			}
			engine := engineOf(info.Dbms)
			if engine == EngineNone {
				// Движок, которого не умеем бэкапить, — не повод молчать, но и
				// притворяться нельзя (см. srvinfo).
				continue
			}
			found = append(found, Candidate{
				Name:           info.Name,
				Kind:           KindClientServer,
				Engine:         engine,
				Coordinate:     NormalizeDB(engine, info.DbServer, info.DbName),
				CoordinateForm: FormSQL,
				DBServer:       info.DbServer,
				DBName:         info.DbName,
				PlatformID:     info.UUID.String(),
				DiscoveredBy:   ProviderRas,
				RegistryHost:   cl.Host,
			})
		}
	}
	return found, nil
}
