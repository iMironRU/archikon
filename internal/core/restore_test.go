package core

import (
	"context"
	"errors"
	"testing"

	"github.com/archikon/archikon/pkg/sdk"
)

// Дерево §7: ключевое различие — та же родословная или другая.
func TestClassifyRestore(t *testing.T) {
	cases := []struct {
		name string
		in   ClassifyInput
		want string
	}{
		{
			"откат поверх себя",
			ClassifyInput{
				PointLineage: "src-1", SourceCoordinate: "srv:1433/buh", TargetCoordinate: "srv:1433/buh",
				LineageBefore: "src-1", SourceStillAlive: true,
			},
			RestoreRollback,
		},
		{
			"восстановление рядом при живом оригинале — форк",
			ClassifyInput{
				PointLineage: "src-1", SourceCoordinate: "srv:1433/buh", TargetCoordinate: "srv:1433/buh_test",
				SourceStillAlive: true,
			},
			RestoreFork,
		},
		{
			"переезд: оригинала на прежнем месте больше нет",
			ClassifyInput{
				PointLineage: "src-1", SourceCoordinate: "srv:1433/buh", TargetCoordinate: "srv2:1433/buh",
				SourceStillAlive: false,
			},
			RestoreRename,
		},
		{
			"на координате была чужая линия — она рвётся",
			ClassifyInput{
				PointLineage: "src-1", SourceCoordinate: "srv:1433/buh", TargetCoordinate: "srv:1433/zup",
				LineageBefore: "src-2", SourceStillAlive: true,
			},
			RestoreOverwrite,
		},
		{
			"чужая линия на своей же координате — всё равно overwrite",
			ClassifyInput{
				PointLineage: "src-1", SourceCoordinate: "srv:1433/buh", TargetCoordinate: "srv:1433/buh",
				LineageBefore: "src-2", SourceStillAlive: true,
			},
			RestoreOverwrite,
		},
		{
			"свободная координата, оригинала нет — переезд",
			ClassifyInput{
				PointLineage: "src-1", SourceCoordinate: "srv:1433/buh", TargetCoordinate: "srv:1433/buh_new",
			},
			RestoreRename,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyRestore(c.in); got != c.want {
				t.Fatalf("тип события = %s, ожидался %s", got, c.want)
			}
		})
	}
}

// restoringMethod фиксирует, с чем ядро позвало Restore.
type restoringMethod struct {
	verifyingMethod
	sawMode     string
	sawDatabase string
	restoreErr  error
	lineage     string
	// onRestore — подсмотреть, что видно снаружи, пока стратегия работает.
	onRestore func()
}

func (m *restoringMethod) Restore(
	_ context.Context, _ sdk.ConnectionInfo, artifact sdk.ArtifactSource, target, mode string,
) (sdk.RestoreEvidence, error) {
	m.sawMode = mode
	if m.onRestore != nil {
		m.onRestore()
	}
	m.sawDatabase = target
	m.sawPath = artifact.LocalPath != ""
	m.sawReader = artifact.Reader != nil
	if m.restoreErr != nil {
		return sdk.RestoreEvidence{}, m.restoreErr
	}
	return sdk.RestoreEvidence{ActualCoordinate: target, LineageOnTarget: m.lineage}, nil
}

func newRestorer(t *testing.T, s *verifySetup) (*Restorer, *restoringMethod) {
	t.Helper()
	method := &restoringMethod{verifyingMethod: *s.method, lineage: "src-1"}
	return &Restorer{
		DB:           s.db,
		Destinations: pluginDestinations{plugin: s.storage},
		Keys:         s.keys,
		Methods: func(string, string) (sdk.MethodStrategy, string, error) {
			return method, "тестовый_метод", nil
		},
		Connections: func(context.Context, ProtectedSource) (sdk.ConnectionInfo, error) {
			return sdk.ConnectionInfo{}, nil
		},
		StagingDir: t.TempDir(),
	}, method
}

func confirm(t *testing.T, s *verifySetup) {
	t.Helper()
	if _, err := s.verifier.ValidateRestorability(context.Background(), s.point(t)); err != nil {
		t.Fatal(err)
	}
}

// Неподтверждённая точка не восстанавливается: обещания, что из неё что-то
// получится, никто не давал (инв. 21).
func TestRestoreRefusesUnconfirmedPoint(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	restorer, _ := newRestorer(t, s)

	_, err := restorer.Run(context.Background(), RestoreRequest{
		PointID:         s.pointID,
		Initiator:       "оператор",
		TargetDatabase:  "buh_restored",
		ReplacementMode: sdk.ModeSafeNewInstance,
		IdempotencyKey:  "key-1",
	})
	if !errors.Is(err, ErrNotRestorable) {
		t.Fatalf("получено %v, ожидался ErrNotRestorable", err)
	}
}

func TestRestoreRunsAndClassifies(t *testing.T) {
	s := newVerifySetup(t, []byte("копия базы"), false, false)
	confirm(t, s)
	restorer, method := newRestorer(t, s)

	res, err := restorer.Run(context.Background(), RestoreRequest{
		PointID:          s.pointID,
		Initiator:        "оператор",
		TargetCoordinate: "srv:1433/buh_test",
		TargetDatabase:   "buh_test",
		ReplacementMode:  sdk.ModeSafeNewInstance,
		IdempotencyKey:   "key-1",
		SourceStillAlive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if method.sawDatabase != "buh_test" || method.sawMode != sdk.ModeSafeNewInstance {
		t.Fatalf("стратегия позвана с %s / %s", method.sawDatabase, method.sawMode)
	}
	// Оригинал жив, координата другая — это форк, а не откат.
	if res.RecognizedType != RestoreFork {
		t.Fatalf("тип события %s", res.RecognizedType)
	}

	var status, recognized string
	if err := s.db.QueryRow(
		`SELECT status, recognized_type FROM D_Restores WHERE id=?`, res.RestoreID,
	).Scan(&status, &recognized); err != nil {
		t.Fatal(err)
	}
	if status != "SUCCESS" || recognized != RestoreFork {
		t.Fatalf("документ: статус=%s тип=%s", status, recognized)
	}
}

// Затирание чужой линии — законный кейс, но только с явным флагом: иначе у
// вытесненного источника молча осиротеют точки.
func TestRestoreRefusesSilentOverwrite(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	confirm(t, s)
	restorer, _ := newRestorer(t, s)

	req := RestoreRequest{
		PointID:          s.pointID,
		Initiator:        "оператор",
		TargetCoordinate: "srv:1433/zup",
		TargetDatabase:   "zup",
		ReplacementMode:  sdk.ModeSafeNewInstance,
		IdempotencyKey:   "key-1",
		LineageBefore:    "src-чужой",
	}
	if _, err := restorer.Run(context.Background(), req); !errors.Is(err, ErrOverwriteNotAllowed) {
		t.Fatalf("получено %v, ожидался ErrOverwriteNotAllowed", err)
	}

	// С явным флагом — проходит и оставляет governance-след.
	req.ReplacementMode = sdk.ModeDestructiveOverwrite
	res, err := restorer.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.RecognizedType != RestoreOverwrite {
		t.Fatalf("тип события %s", res.RecognizedType)
	}

	var class string
	if err := s.db.QueryRow(
		`SELECT alert_class FROM D_Alerts WHERE alert_type=?`, AlertDestructiveRestore).Scan(&class); err != nil {
		t.Fatalf("след destructive overwrite не зафиксирован: %v", err)
	}
	if class != sdk.ClassGovernance {
		t.Fatalf("класс алерта %s: адресат — ответственный за ПДн, а не дежурный", class)
	}
}

// Форк — новая поверхность с теми же данными: это governance, а не «инфо».
func TestRestoreForkRaisesGovernance(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	confirm(t, s)
	restorer, _ := newRestorer(t, s)

	if _, err := restorer.Run(context.Background(), RestoreRequest{
		PointID:          s.pointID,
		Initiator:        "оператор",
		TargetCoordinate: "srv:1433/buh_test",
		TargetDatabase:   "buh_test",
		ReplacementMode:  sdk.ModeSafeNewInstance,
		IdempotencyKey:   "key-1",
		SourceStillAlive: true,
	}); err != nil {
		t.Fatal(err)
	}

	var class string
	if err := s.db.QueryRow(
		`SELECT alert_class FROM D_Alerts WHERE alert_type=?`, AlertForkCreated).Scan(&class); err != nil {
		t.Fatalf("появление копии не зафиксировано: %v", err)
	}
	if class != sdk.ClassGovernance {
		t.Fatalf("класс алерта %s", class)
	}
}

// Откат, сделанный самим Архиконом, распознаётся молча (§7): это штатная
// операция, а не новость.
func TestRestoreRollbackIsSilent(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	confirm(t, s)
	restorer, _ := newRestorer(t, s)

	res, err := restorer.Run(context.Background(), RestoreRequest{
		PointID:          s.pointID,
		Initiator:        "оператор",
		TargetCoordinate: "srv:1433/buh", // та же координата, что у источника
		TargetDatabase:   "buh",
		ReplacementMode:  sdk.ModeSafeNewInstance,
		IdempotencyKey:   "key-1",
		LineageBefore:    "src-1",
		SourceStillAlive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.RecognizedType != RestoreRollback {
		t.Fatalf("тип события %s, ожидался откат", res.RecognizedType)
	}

	var alerts int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM D_Alerts`).Scan(&alerts); err != nil {
		t.Fatal(err)
	}
	if alerts != 0 {
		t.Fatalf("штатный откат породил %d алертов", alerts)
	}
}

// Идемпотентность (инв. 29): повтор с тем же ключом — не второй restore.
func TestRestoreIsIdempotent(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	confirm(t, s)
	restorer, _ := newRestorer(t, s)

	req := RestoreRequest{
		PointID:          s.pointID,
		Initiator:        "оператор",
		TargetCoordinate: "srv:1433/buh_test",
		TargetDatabase:   "buh_test",
		ReplacementMode:  sdk.ModeSafeNewInstance,
		IdempotencyKey:   "key-1",
		SourceStillAlive: true,
	}
	if _, err := restorer.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := restorer.Run(context.Background(), req); !errors.Is(err, ErrDuplicateRestore) {
		t.Fatalf("повтор прошёл как новое восстановление: %v", err)
	}

	var docs int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM D_Restores`).Scan(&docs); err != nil {
		t.Fatal(err)
	}
	if docs != 1 {
		t.Fatalf("документов восстановления %d", docs)
	}
}

// Упавшее восстановление закрывает документ, а не оставляет его RUNNING.
func TestRestoreFailureClosesDocument(t *testing.T) {
	s := newVerifySetup(t, []byte("копия"), false, false)
	confirm(t, s)
	restorer, method := newRestorer(t, s)
	method.restoreErr = errors.New("СУБД отказала")

	if _, err := restorer.Run(context.Background(), RestoreRequest{
		PointID:         s.pointID,
		Initiator:       "оператор",
		TargetDatabase:  "buh_test",
		ReplacementMode: sdk.ModeSafeNewInstance,
		IdempotencyKey:  "key-1",
	}); err == nil {
		t.Fatal("ошибка восстановления проглочена")
	}

	var status string
	if err := s.db.QueryRow(`SELECT status FROM D_Restores WHERE idempotency_key='key-1'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" {
		t.Fatalf("документ остался в статусе %s", status)
	}
}

// Зашифрованная точка восстанавливается через расшифровку, и стратегии
// достаётся то, что просит её манифест.
func TestRestoreDecryptsAndRespectsRequiresFile(t *testing.T) {
	s := newVerifySetup(t, []byte("персональные данные"), true, true)
	confirm(t, s)
	restorer, method := newRestorer(t, s)

	if _, err := restorer.Run(context.Background(), RestoreRequest{
		PointID:         s.pointID,
		Initiator:       "оператор",
		TargetDatabase:  "buh_test",
		ReplacementMode: sdk.ModeSafeNewInstance,
		IdempotencyKey:  "key-1",
	}); err != nil {
		t.Fatal(err)
	}
	if !method.sawPath || method.sawReader {
		t.Fatal("стратегии, требующей файл, отдали поток")
	}
}
