// Package core — алгоритмы ядра: pre-flight, ротация, классификация событий.
//
// Ядро — единственное место, которое знает и стратегию, и назначение сразу.
// Стратегия не знает, куда транспортируют; плагин не знает, что за данные
// пришли. Сводит их ядро (инв. 24).
package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/archikon/archikon/pkg/sdk"
)

// SpaceReserve — запас сверх оценки. Оценка приблизительна (база растёт между
// estimate и concurrent put), а упереться в ноль посреди заливки терабайта
// дороже, чем отказаться заранее.
const SpaceReserve = 0.1

// TransportMode — как ядро повезёт данные.
type TransportMode string

const (
	// TransportStream — io.Pipe: стратегия пишет в Writer, данные текут в put.
	TransportStream TransportMode = "STREAM"
	// TransportStaging — ядро стейджит в temp, затем put целиком.
	TransportStaging TransportMode = "STAGING"
)

// PreflightRequest — вход проверки. Ядро уже знает, какой стратегией и в какое
// назначение пойдёт задача.
type PreflightRequest struct {
	Method      sdk.MethodStrategy
	Storage     sdk.StoragePlugin
	Conn        sdk.ConnectionInfo
	Creds       []byte
	StagingFree int64 // свободно на источнике под temp; ядро меряет само
}

// PreflightResult — решение до запуска.
type PreflightResult struct {
	Transport   TransportMode
	Estimate    sdk.EstimateSize
	FreeAtDest  int64
	TotalAtDest int64
}

// Причины отказа. Каждая — повод для операционного алерта с внятным текстом:
// «не влезет и почему», а не «упало через три часа».
var (
	ErrSourceUnavailable = errors.New("источник недоступен для бэкапа")
	ErrNoSpaceAtDest     = errors.New("на назначении не хватает места")
	ErrNoSpaceForStaging = errors.New("на источнике не хватает места под временный файл")
)

// SpaceError несёт цифры, чтобы алерт объяснял, чего именно не хватило.
type SpaceError struct {
	Reason   error
	Need     int64
	Free     int64
	Location string
}

func (e *SpaceError) Error() string {
	return fmt.Sprintf("%v: нужно %d байт, свободно %d (%s)", e.Reason, e.Need, e.Free, e.Location)
}

func (e *SpaceError) Unwrap() error { return e.Reason }

// UnavailableError объясняет, почему источник не годится прямо сейчас.
type UnavailableError struct {
	Status  string
	Reasons []string
}

// Error — причины словами стратегии: это текст для оператора в задаче и
// алерте, а не отладочный дамп (статус probe — без «DEGRADED [...]»).
func (e *UnavailableError) Error() string {
	if len(e.Reasons) == 0 {
		return fmt.Sprintf("%v: проверка перед копией не прошла (%s)", ErrSourceUnavailable, e.Status)
	}
	return fmt.Sprintf("%v: %s", ErrSourceUnavailable, strings.Join(e.Reasons, "; "))
}

func (e *UnavailableError) Unwrap() error { return ErrSourceUnavailable }

// Preflight — шаги 2–7 алгоритма (design-doc §5.1). Семафор одной активной
// задачи на источник (инв. 22) держит оркестратор снаружи: он же решает,
// отложить задачу или отказать.
//
// Смысл всей проверки: отказать заранее с внятной причиной.
func Preflight(ctx context.Context, req PreflightRequest) (PreflightResult, error) {
	var res PreflightResult

	probe, err := req.Method.Probe(ctx, req.Conn)
	if err != nil {
		return res, fmt.Errorf("проверить источник: %w", err)
	}
	// DEGRADED — это «СУБД не видна или нет прав на бэкап»: снять копию нельзя,
	// пробовать бессмысленно.
	if probe.Status != sdk.ProbeOK {
		return res, &UnavailableError{Status: probe.Status, Reasons: probe.Reasons}
	}

	est, err := req.Method.Estimate(ctx, req.Conn)
	if err != nil {
		return res, fmt.Errorf("оценить размер копии: %w", err)
	}
	res.Estimate = est

	free, total, err := req.Storage.CheckQuota(ctx, req.Creds)
	if err != nil {
		return res, fmt.Errorf("узнать место на назначении: %w", err)
	}
	res.FreeAtDest, res.TotalAtDest = free, total

	needAtDest := withReserve(est.FinalBytes)
	if needAtDest > free {
		return res, &SpaceError{
			Reason: ErrNoSpaceAtDest, Need: needAtDest, Free: free, Location: "назначение",
		}
	}

	res.Transport = TransportStaging
	if req.Method.Manifest().SupportsStreaming && req.Storage.Manifest().SupportsStreaming {
		res.Transport = TransportStream
	}

	// Staging проверяем только если он действительно будет: при потоке
	// временный файл не создаётся и место на источнике не нужно.
	if res.Transport == TransportStaging {
		needStaging := withReserve(est.StagingBytes)
		if needStaging == 0 {
			// Непотоковый метод обязан назвать размер staging: иначе ядро
			// не знает, влезет ли temp, и узнает об этом на середине.
			needStaging = withReserve(est.FinalBytes)
		}
		if needStaging > req.StagingFree {
			return res, &SpaceError{
				Reason: ErrNoSpaceForStaging, Need: needStaging,
				Free: req.StagingFree, Location: "источник",
			}
		}
	}

	return res, nil
}

func withReserve(bytes int64) int64 {
	if bytes <= 0 {
		return 0
	}
	return bytes + int64(float64(bytes)*SpaceReserve)
}
