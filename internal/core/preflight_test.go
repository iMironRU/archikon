package core

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/archikon/archikon/pkg/sdk"
)

// fakeMethod — стратегия, отвечающая заранее заданным. Ядру для pre-flight
// нужны только probe, estimate и манифест.
type fakeMethod struct {
	manifest sdk.MethodManifest
	probe    sdk.ProbeResult
	estimate sdk.EstimateSize
	probeErr error
}

func (f *fakeMethod) Manifest() sdk.MethodManifest { return f.manifest }
func (f *fakeMethod) Probe(context.Context, sdk.ConnectionInfo) (sdk.ProbeResult, error) {
	return f.probe, f.probeErr
}
func (f *fakeMethod) Estimate(context.Context, sdk.ConnectionInfo) (sdk.EstimateSize, error) {
	return f.estimate, nil
}
func (f *fakeMethod) Produce(context.Context, sdk.ConnectionInfo, sdk.ProduceTarget) (sdk.ProduceResult, error) {
	return sdk.ProduceResult{}, nil
}
func (f *fakeMethod) ValidateRestorability(context.Context, sdk.ConnectionInfo, sdk.ArtifactSource) (bool, error) {
	return true, nil
}
func (f *fakeMethod) Restore(context.Context, sdk.ConnectionInfo, sdk.ArtifactSource, string, string) (sdk.RestoreEvidence, error) {
	return sdk.RestoreEvidence{}, nil
}
func (f *fakeMethod) ReadLineage(context.Context, sdk.ConnectionInfo) (string, error) { return "", nil }
func (f *fakeMethod) ReadRestoreSignal(context.Context, sdk.ConnectionInfo) (sdk.RestoreSignal, error) {
	return sdk.RestoreSignal{}, nil
}
func (f *fakeMethod) Cleanup(context.Context, string) error { return nil }

// fakeStorage — назначение с заданным манифестом и свободным местом.
type fakeStorage struct {
	manifest sdk.StorageManifest
	free     int64
	total    int64
	deleted  []string
	failNext bool
}

func (f *fakeStorage) Manifest() sdk.StorageManifest { return f.manifest }
func (f *fakeStorage) Put(context.Context, string, io.Reader, []byte) (int64, error) {
	return 0, nil
}
func (f *fakeStorage) Fetch(context.Context, string, []byte) (io.ReadCloser, error) { return nil, nil }
func (f *fakeStorage) FetchRange(context.Context, string, int64, int64, []byte) (io.ReadCloser, error) {
	return nil, nil
}
func (f *fakeStorage) List(context.Context, string, []byte) ([]string, error) { return nil, nil }
func (f *fakeStorage) Delete(_ context.Context, key string, _ []byte) error {
	if f.failNext {
		f.failNext = false
		return errors.New("назначение недоступно")
	}
	f.deleted = append(f.deleted, key)
	return nil
}
func (f *fakeStorage) CheckIntegrity(context.Context, string, int64, []byte) (bool, error) {
	return true, nil
}
func (f *fakeStorage) CheckQuota(context.Context, []byte) (int64, int64, error) {
	return f.free, f.total, nil
}

func streamingRequest() PreflightRequest {
	return PreflightRequest{
		Method: &fakeMethod{
			manifest: sdk.MethodManifest{SupportsStreaming: true},
			probe:    sdk.ProbeResult{Status: sdk.ProbeOK},
			estimate: sdk.EstimateSize{FinalBytes: 1000},
		},
		Storage: &fakeStorage{
			manifest: sdk.StorageManifest{SupportsStreaming: true},
			free:     10_000, total: 100_000,
		},
	}
}

func TestPreflightChoosesStreamWhenBothSidesSupport(t *testing.T) {
	res, err := Preflight(context.Background(), streamingRequest())
	if err != nil {
		t.Fatal(err)
	}
	if res.Transport != TransportStream {
		t.Fatalf("транспорт %s, ожидался поток", res.Transport)
	}
}

func TestPreflightFallsBackToStaging(t *testing.T) {
	req := streamingRequest()
	req.Method.(*fakeMethod).manifest.SupportsStreaming = false
	req.Method.(*fakeMethod).estimate = sdk.EstimateSize{StagingBytes: 1000, FinalBytes: 1000}
	req.StagingFree = 5_000

	res, err := Preflight(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Transport != TransportStaging {
		t.Fatalf("транспорт %s, ожидался staging", res.Transport)
	}
}

// Отказ заранее с внятной причиной — весь смысл pre-flight.
func TestPreflightRefusesWhenDestinationFull(t *testing.T) {
	req := streamingRequest()
	req.Storage.(*fakeStorage).free = 500

	_, err := Preflight(context.Background(), req)
	if !errors.Is(err, ErrNoSpaceAtDest) {
		t.Fatalf("ожидался отказ по месту на назначении, получено %v", err)
	}
	var spaceErr *SpaceError
	if !errors.As(err, &spaceErr) || spaceErr.Need <= spaceErr.Free {
		t.Fatalf("отказ без цифр для алерта: %v", err)
	}
}

func TestPreflightRefusesWhenStagingDoesNotFit(t *testing.T) {
	req := streamingRequest()
	req.Method.(*fakeMethod).manifest.SupportsStreaming = false
	req.Method.(*fakeMethod).estimate = sdk.EstimateSize{StagingBytes: 8_000, FinalBytes: 1000}
	req.StagingFree = 1_000

	if _, err := Preflight(context.Background(), req); !errors.Is(err, ErrNoSpaceForStaging) {
		t.Fatalf("ожидался отказ по месту на источнике, получено %v", err)
	}
}

// При потоке временный файл не создаётся — место на источнике не требуется.
func TestPreflightIgnoresStagingWhenStreaming(t *testing.T) {
	req := streamingRequest()
	req.Method.(*fakeMethod).estimate = sdk.EstimateSize{StagingBytes: 1_000_000, FinalBytes: 1000}
	req.StagingFree = 0

	res, err := Preflight(context.Background(), req)
	if err != nil {
		t.Fatalf("поток отвергнут из-за неиспользуемого staging: %v", err)
	}
	if res.Transport != TransportStream {
		t.Fatalf("транспорт %s, ожидался поток", res.Transport)
	}
}

// Непотоковый метод, не назвавший размер staging, всё равно должен пройти
// проверку места: ядро не имеет права узнать о нехватке на середине.
func TestPreflightAssumesStagingSizeWhenNotReported(t *testing.T) {
	req := streamingRequest()
	req.Method.(*fakeMethod).manifest.SupportsStreaming = false
	req.Method.(*fakeMethod).estimate = sdk.EstimateSize{FinalBytes: 5_000}
	req.StagingFree = 1_000

	if _, err := Preflight(context.Background(), req); !errors.Is(err, ErrNoSpaceForStaging) {
		t.Fatalf("ожидался отказ по staging, получено %v", err)
	}
}

func TestPreflightRefusesDegradedSource(t *testing.T) {
	req := streamingRequest()
	req.Method.(*fakeMethod).probe = sdk.ProbeResult{
		Status:  sdk.ProbeDegraded,
		Reasons: []string{"нет прав BACKUP DATABASE"},
	}

	_, err := Preflight(context.Background(), req)
	if !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("ожидался отказ по недоступности, получено %v", err)
	}
	var unavailable *UnavailableError
	if !errors.As(err, &unavailable) || len(unavailable.Reasons) == 0 {
		t.Fatalf("отказ без причины для алерта: %v", err)
	}
}
