//go:build windows

package main

import (
	"context"
	"log"
	"time"

	"golang.org/x/sys/windows/svc"
)

// serviceName — имя службы; его же ставит установщик (deploy/windows).
const serviceName = "Archikon"

// isWindowsService — демон запущен диспетчером служб, а не из консоли.
func isWindowsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

// runService — демон как служба Windows (v1.17). Останов и завершение работы
// системы отменяют контекст — как Ctrl+C в консоли; пока демон штатно
// закрывает задачи и базу, диспетчер служб получает «останавливаюсь» с
// растущим шагом, чтобы не счёл службу зависшей.
func runService(run func(ctx context.Context) error) error {
	return svc.Run(serviceName, &windowsService{run: run})
}

type windowsService struct {
	run func(ctx context.Context) error
}

func (s *windowsService) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.run(ctx) }()

	running := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	status <- running
	for {
		select {
		case err := <-done:
			// Демон закончил сам — значит, с ошибкой: ненулевой код даёт
			// диспетчеру служб перезапустить службу по правилам восстановления.
			if err != nil {
				log.Printf("archikond: %v", err)
				return false, 1
			}
			return false, 0
		case req := <-requests:
			switch req.Cmd {
			case svc.Interrogate:
				status <- req.CurrentStatus
			case svc.Stop, svc.Shutdown:
				log.Print("archikon: остановка по запросу диспетчера служб")
				cancel()
				return false, waitStopped(done, status)
			}
		}
	}
}

// waitStopped ждёт штатной остановки, сообщая диспетчеру служб, что работа
// идёт: идущая задача копии закрывается не мгновенно.
func waitStopped(done <-chan error, status chan<- svc.Status) uint32 {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for checkpoint := uint32(1); ; checkpoint++ {
		status <- svc.Status{State: svc.StopPending, CheckPoint: checkpoint, WaitHint: 15000}
		select {
		case err := <-done:
			if err != nil {
				log.Printf("archikond: при остановке: %v", err)
				return 1
			}
			return 0
		case <-tick.C:
		}
	}
}
