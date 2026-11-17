package scan

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	rclient "github.com/khorevaa/ras-client"
)

// RasCluster — кластер глазами предпросмотра: то, что ras отдаёт без учётки
// администратора кластера.
type RasCluster struct {
	UUID  string    `json:"uuid"`
	Name  string    `json:"name"`
	Host  string    `json:"host"`
	Bases []RasBase `json:"bases"`
}

// RasBase — краткая запись о базе (имя + uuid).
type RasBase struct {
	UUID string `json:"uuid"`
	Name string `json:"name"`
}

// RasPort — порт сервера администрирования 1С (ras).
const RasPort = 1545

// ProbeRas подключается к ras и возвращает кластеры с их базами — краткий
// список. Нужен предпросмотру: показать содержимое сервера и запросить учётку
// администратора кластера для полных параметров (решение: ras — приоритетный
// способ обнаружения, шара srvinfo — запасная).
func ProbeRas(ctx context.Context, address string) ([]RasCluster, error) {
	client := rclient.NewClient(address)
	defer client.Close()
	clusters, err := client.GetClusters(ctx)
	if err != nil {
		return nil, fmt.Errorf("ras %s: кластеры: %w", address, err)
	}
	out := make([]RasCluster, 0, len(clusters))
	for _, cl := range clusters {
		rc := RasCluster{UUID: cl.UUID.String(), Name: cl.Name, Host: cl.Host}
		infobases, err := client.GetClusterInfobases(ctx, cl.UUID)
		if err != nil {
			return nil, fmt.Errorf("ras %s: базы кластера %s: %w", address, cl.Name, err)
		}
		for _, ib := range infobases {
			rc.Bases = append(rc.Bases, RasBase{UUID: ib.UUID.String(), Name: ib.Name})
		}
		out = append(out, rc)
	}
	return out, nil
}

// ScanRasNetwork ищет в IPv4-подсети CIDR хосты с открытым TCP-портом RasPort.
// Параллельный перебор с таймаутом на соединение; возвращает адреса «host».
func ScanRasNetwork(ctx context.Context, cidr string) ([]string, error) {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, fmt.Errorf("не подсеть %q: %w", cidr, err)
	}
	ip4 := ipnet.IP.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("поддерживаются только IPv4-подсети")
	}
	ones, bits := ipnet.Mask.Size()
	if bits != 32 || bits-ones > 8 {
		return nil, fmt.Errorf("подсеть слишком большая: перебирать /%d неразумно", bits-ones)
	}

	// Перечислить адреса. Сетевой и broadcast не пропускаем специально — на них
	// никто не ответит, это два лишних соединения, не ошибка.
	var addrs []string
	for ip := append(net.IP(nil), ip4...); ipnet.Contains(ip); incIP4(ip) {
		addrs = append(addrs, ip.String())
	}

	var (
		mu    sync.Mutex
		found []string
		wg    sync.WaitGroup
		sem   = make(chan struct{}, 128)
	)
	for _, host := range addrs {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(host string) {
			defer wg.Done()
			defer func() { <-sem }()
			conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(RasPort)), 600*time.Millisecond)
			if err == nil {
				conn.Close()
				mu.Lock()
				found = append(found, host)
				mu.Unlock()
			}
		}(host)
	}
	wg.Wait()
	return found, nil
}

// incIP4 — прибавить единицу к IPv4-адресу (big-endian, последний байт младший).
func incIP4(ip net.IP) {
	for j := len(ip) - 1; j >= 0; j-- {
		ip[j]++
		if ip[j] > 0 {
			break
		}
	}
}
