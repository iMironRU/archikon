package vss

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"testing"

	"github.com/archikon/archikon/internal/onec"
	"github.com/archikon/archikon/pkg/sdk"
)

// ── Подменный снимок ─────────────────────────────────────────────────────
//
// Снимок копирует каталог в момент Snapshot: дальнейшие правки живого каталога
// в него уже не попадают — ровно то свойство, ради которого нужен VSS.

type copySnapshotter struct {
	checkErr    error
	releaseErrs []error // по очереди на каждый Release
	afterSnap   func()  // что делать с живым каталогом сразу после снимка
	snapshots   []*copySnapshot
}

type copySnapshot struct {
	owner    *copySnapshotter
	path     string
	released int
}

func (c *copySnapshotter) Check() error { return c.checkErr }

func (c *copySnapshotter) Snapshot(_ context.Context, dir string) (Snapshot, error) {
	if c.checkErr != nil {
		return nil, c.checkErr
	}
	root, err := os.MkdirTemp("", "snap-*")
	if err != nil {
		return nil, err
	}
	if err := copyTree(dir, root); err != nil {
		return nil, err
	}
	snap := &copySnapshot{owner: c, path: root}
	c.snapshots = append(c.snapshots, snap)
	if c.afterSnap != nil {
		c.afterSnap()
	}
	return snap, nil
}

func (s *copySnapshot) Path() string { return s.path }

func (s *copySnapshot) Release() error {
	if len(s.owner.releaseErrs) > 0 {
		err := s.owner.releaseErrs[0]
		s.owner.releaseErrs = s.owner.releaseErrs[1:]
		if err != nil {
			return err
		}
	}
	s.released++
	return os.RemoveAll(s.path)
}

func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(full string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, full)
		dst := filepath.Join(to, rel)
		if entry.IsDir() {
			return os.MkdirAll(dst, 0o750)
		}
		raw, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, raw, 0o640)
	})
}

// ── Фикстура файловой базы ───────────────────────────────────────────────

const testPageSize = 4096

// infobaseBytes — правдоподобный 1Cv8.1CD: заголовок 8.3.8 и pages страниц.
func infobaseBytes(pages uint32, fill byte) []byte {
	raw := bytes.Repeat([]byte{fill}, int(pages)*testPageSize)
	copy(raw, signature)
	copy(raw[8:12], []byte{8, 3, 8, 0})
	binary.LittleEndian.PutUint32(raw[12:16], pages)
	binary.LittleEndian.PutUint32(raw[16:20], 1)
	binary.LittleEndian.PutUint32(raw[20:24], testPageSize)
	if pages >= 3 {
		// Служебные страницы формата 8.3.8: свободные страницы и корневой объект.
		copy(raw[testPageSize:], []byte{0x1C, 0xFF})
		copy(raw[2*testPageSize:], []byte{0x1C, 0xFD})
	}
	return raw
}

// withoutRoot — база с правильными заголовком и длиной, но без корневого объекта.
func withoutRoot() []byte {
	raw := infobaseBytes(3, 0xAB)
	copy(raw[2*testPageSize:], []byte{0, 0})
	return raw
}

func putFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o640); err != nil {
		t.Fatal(err)
	}
}

// makeInfobase раскладывает каталог, похожий на живую базу (снято с машины
// разработки: DemoTrd, DemoHRMCorp).
func makeInfobase(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "DemoTrd")
	files := map[string][]byte{
		"1Cv8.1CD":                   infobaseBytes(3, 0xAB),
		"1Cv8snc.1CD":                infobaseBytes(1, 0x01),
		"1Cv8Log/1Cv8.lgf":           []byte("словарь журнала"),
		"1Cv8Log/20260810000000.lgp": []byte("журнал за неделю"),
		"1Cv8JobScheduler/jobs.dat":  []byte("задания"),
		".archikon-id":               []byte(`{"native_id":"src-1","path":"D:\\bases\\DemoTrd"}`),
		"DoNotCopy.txt":              []byte("87278ffd-… не копировать"),
		"1Cv8.1CL":                   nil,
		"1Cv8.1CD.cfl":               nil,
		"1Cv8.cgr":                   nil,
		"1Cv8tmp.1CD":                infobaseBytes(1, 0x02),
		"1Cv8JobScheduler/exec.lck":  nil,
		"1Cv8FTxt/index.dat":         []byte("индекс ППД"),
		"1Cv8FTxt2/index.dat":        []byte("индекс ППД 2"),
		"1CHelpIndex/help.idx":       []byte("индекс справки"),
		"1Cv8Temp/tmp.dat":           []byte("временное"),
		"Вложенная/1Cv8.1CD":         infobaseBytes(1, 0x03),
		"Вложенная/1Cv8Log/1Cv8.lgf": []byte("чужой журнал"),
	}
	for rel, body := range files {
		putFile(t, filepath.Join(dir, filepath.FromSlash(rel)), body)
	}
	return dir
}

func connFor(dir string) sdk.ConnectionInfo {
	return sdk.ConnectionInfo{Conn1C: onec.FileConnect(dir)}
}

// tarEntries — содержимое артефакта: путь → тело (для файлов).
func tarEntries(t *testing.T, artifact []byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(artifact))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			out[h.Name] = body
		}
	}
}

func produce(t *testing.T, s *Strategy, dir string) []byte {
	t.Helper()
	var buf bytes.Buffer
	res, err := s.Produce(context.Background(), connFor(dir), sdk.ProduceTarget{Writer: &buf})
	if err != nil {
		t.Fatal(err)
	}
	if res.BytesWritten != int64(buf.Len()) {
		t.Fatalf("стратегия насчитала %d байт, записано %d", res.BytesWritten, buf.Len())
	}
	return buf.Bytes()
}

// ── Снятие копии ─────────────────────────────────────────────────────────

func TestProduceKeepsDataAndSkipsWhatPlatformRecreates(t *testing.T) {
	dir := makeInfobase(t)
	snaps := &copySnapshotter{}
	entries := tarEntries(t, produce(t, NewWithSnapshotter(snaps), dir))

	var names []string
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)

	want := []string{
		".archikon-id",
		"1Cv8.1CD",
		"1Cv8JobScheduler/jobs.dat",
		"1Cv8Log/1Cv8.lgf",
		"1Cv8Log/20260810000000.lgp",
		"1Cv8snc.1CD",
	}
	if strings.Join(names, "\n") != strings.Join(want, "\n") {
		t.Fatalf("состав копии:\n%s\nожидался:\n%s", strings.Join(names, "\n"), strings.Join(want, "\n"))
	}
	if !bytes.Equal(entries["1Cv8.1CD"], infobaseBytes(3, 0xAB)) {
		t.Fatal("файл базы в копии не совпадает с исходным")
	}
}

// БСП прямо просит не класть DoNotCopy.txt в резервную копию: по нему
// восстановленный экземпляр понимает, что он копия, и не шлёт почту от имени
// оригинала.
func TestDoNotCopyNeverReachesArtifact(t *testing.T) {
	dir := makeInfobase(t)
	entries := tarEntries(t, produce(t, NewWithSnapshotter(&copySnapshotter{}), dir))
	for name := range entries {
		if strings.EqualFold(filepath.Base(name), "DoNotCopy.txt") {
			t.Fatalf("в копию попал %s", name)
		}
	}
}

// Пользователи работают дальше (инв. 17): всё, что они меняют после снимка,
// в копию попасть не может — читаем снимок, а не живой каталог.
func TestProduceReadsSnapshotNotLiveDirectory(t *testing.T) {
	dir := makeInfobase(t)
	snaps := &copySnapshotter{afterSnap: func() {
		putFile(t, filepath.Join(dir, "1Cv8.1CD"), infobaseBytes(5, 0xCD))
		putFile(t, filepath.Join(dir, "1Cv8Log", "20260817000000.lgp"), []byte("после снимка"))
	}}
	entries := tarEntries(t, produce(t, NewWithSnapshotter(snaps), dir))

	if !bytes.Equal(entries["1Cv8.1CD"], infobaseBytes(3, 0xAB)) {
		t.Fatal("в копию попала база, изменённая после снимка")
	}
	if _, ok := entries["1Cv8Log/20260817000000.lgp"]; ok {
		t.Fatal("в копию попал файл, появившийся после снимка")
	}
	if snaps.snapshots[0].released != 1 {
		t.Fatal("снимок не освобождён после копии")
	}
}

func TestProduceRefusesBrokenDatabaseInSnapshot(t *testing.T) {
	dir := makeInfobase(t)
	// Заголовок обещает 3 страницы, на диске две — так выглядит снимок,
	// пришедшийся на момент дописывания файла.
	putFile(t, filepath.Join(dir, "1Cv8.1CD"), infobaseBytes(3, 0xAB)[:2*testPageSize])

	snaps := &copySnapshotter{}
	var buf bytes.Buffer
	_, err := NewWithSnapshotter(snaps).Produce(context.Background(), connFor(dir), sdk.ProduceTarget{Writer: &buf})
	if !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("оборванная база ушла в копию: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatal("в назначение успели уйти данные оборванной базы")
	}
	if snaps.snapshots[0].released != 1 {
		t.Fatal("снимок не освобождён на аварийном пути")
	}
}

func TestProduceToStagingPath(t *testing.T) {
	dir := makeInfobase(t)
	staged := filepath.Join(t.TempDir(), "point.staging")
	res, err := NewWithSnapshotter(&copySnapshotter{}).Produce(
		context.Background(), connFor(dir), sdk.ProduceTarget{LocalPath: staged})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(raw)) != res.BytesWritten {
		t.Fatalf("в staging %d байт, стратегия насчитала %d", len(raw), res.BytesWritten)
	}
	if _, ok := tarEntries(t, raw)["1Cv8.1CD"]; !ok {
		t.Fatal("в staging нет файла базы")
	}
}

// Инв. 23: снимок не должен пережить задачу. Не освободился сразу — его
// добирает Cleanup, который ядро зовёт всегда.
func TestCleanupReleasesSnapshotThatFailedToRelease(t *testing.T) {
	dir := makeInfobase(t)
	snaps := &copySnapshotter{releaseErrs: []error{errors.New("VSS занят")}}
	s := NewWithSnapshotter(snaps)
	produce(t, s, dir)

	if snaps.snapshots[0].released != 0 {
		t.Fatal("снимок числится освобождённым, хотя Release упал")
	}
	if err := s.Cleanup(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if snaps.snapshots[0].released != 1 {
		t.Fatal("Cleanup не добрал неосвобождённый снимок")
	}
}

func TestEstimateCountsOnlyWhatGoesIntoCopy(t *testing.T) {
	dir := makeInfobase(t)
	est, err := NewWithSnapshotter(&copySnapshotter{}).Estimate(context.Background(), connFor(dir))
	if err != nil {
		t.Fatal(err)
	}
	entries := tarEntries(t, produce(t, NewWithSnapshotter(&copySnapshotter{}), dir))
	var want int64
	for _, body := range entries {
		want += int64(len(body))
	}
	// Вложенная база в оценку попадает (оценка не ищет вложенных баз), но
	// здесь её доля — одна страница; главное, что индексы и временное не
	// посчитаны.
	if est.FinalBytes < want || est.FinalBytes > want+testPageSize+int64(len("чужой журнал")) {
		t.Fatalf("оценка %d, в копии %d", est.FinalBytes, want)
	}
}

// ── Probe ────────────────────────────────────────────────────────────────

func TestProbe(t *testing.T) {
	dir := makeInfobase(t)
	garbage := filepath.Join(t.TempDir(), "garbage")
	putFile(t, filepath.Join(garbage, DatabaseFile), []byte("это не база 1С, а просто текстовый файл"))

	cases := []struct {
		name   string
		conn   sdk.ConnectionInfo
		snaps  *copySnapshotter
		status string
	}{
		{"файловая база", connFor(dir), &copySnapshotter{}, sdk.ProbeOK},
		{"клиент-серверная", sdk.ConnectionInfo{Conn1C: `Srvr="srv";Ref="buh";`}, &copySnapshotter{}, sdk.ProbeImpossible},
		{"без подключения", sdk.ConnectionInfo{}, &copySnapshotter{}, sdk.ProbeImpossible},
		{"сетевая шара", connFor(`\\fs\share\buh`), &copySnapshotter{}, sdk.ProbeImpossible},
		{"файла нет", connFor(filepath.Join(t.TempDir(), "нет")), &copySnapshotter{}, sdk.ProbeImpossible},
		{"не база", connFor(garbage), &copySnapshotter{}, sdk.ProbeImpossible},
		{"нет прав на снимки", connFor(dir), &copySnapshotter{checkErr: ErrSnapshotsUnavailable}, sdk.ProbeDegraded},
	}
	for _, tc := range cases {
		got, err := NewWithSnapshotter(tc.snaps).Probe(context.Background(), tc.conn)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.Status != tc.status {
			t.Fatalf("%s: статус %s %v, ожидался %s", tc.name, got.Status, got.Reasons, tc.status)
		}
		if got.Status != sdk.ProbeOK && len(got.Reasons) == 0 {
			t.Fatalf("%s: отказ без причины — оператору нечего прочитать в алерте", tc.name)
		}
	}
}

// ── Verify ───────────────────────────────────────────────────────────────

func validate(t *testing.T, artifact io.Reader) (bool, error) {
	t.Helper()
	return NewWithSnapshotter(&copySnapshotter{}).ValidateRestorability(
		context.Background(), sdk.ConnectionInfo{}, sdk.ArtifactSource{Reader: artifact})
}

func TestValidateAcceptsOwnArtifact(t *testing.T) {
	artifact := produce(t, NewWithSnapshotter(&copySnapshotter{}), makeInfobase(t))
	ok, err := validate(t, bytes.NewReader(artifact))
	if err != nil || !ok {
		t.Fatalf("собственная копия не прошла проверку: %v %v", ok, err)
	}
}

// craft собирает архив руками — чтобы получить то, чего Produce не выпустит.
func craft(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: int64(len(body)), Mode: 0o640}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestValidateRejectsStructurallyBrokenCopies(t *testing.T) {
	full := produce(t, NewWithSnapshotter(&copySnapshotter{}), makeInfobase(t))

	cases := map[string][]byte{
		"нет файла базы":         craft(t, map[string][]byte{"1Cv8Log/1Cv8.lgf": []byte("x")}),
		"база короче заголовка":  craft(t, map[string][]byte{"1Cv8.1CD": infobaseBytes(3, 1)[:2*testPageSize]}),
		"база длиннее заголовка": craft(t, map[string][]byte{"1Cv8.1CD": append(infobaseBytes(2, 1), make([]byte, testPageSize)...)}),
		"не база 1С":             craft(t, map[string][]byte{"1Cv8.1CD": bytes.Repeat([]byte("x"), testPageSize)}),
		"нет корневого объекта":  craft(t, map[string][]byte{"1Cv8.1CD": withoutRoot()}),
		"путь наружу":            craft(t, map[string][]byte{"1Cv8.1CD": infobaseBytes(1, 1), "../evil.txt": []byte("x")}),
		"абсолютный путь":        craft(t, map[string][]byte{"1Cv8.1CD": infobaseBytes(1, 1), "/etc/evil": []byte("x")}),
		"архив оборван":          full[:len(full)/2],
		"не архив вовсе":         []byte("просто байты, а не tar"),
	}
	for name, artifact := range cases {
		ok, err := validate(t, bytes.NewReader(artifact))
		if err != nil {
			t.Fatalf("%s: структурный дефект выдан за ошибку вызова: %v", name, err)
		}
		if ok {
			t.Fatalf("%s: битая копия признана восстановимой", name)
		}
	}
}

type failingReader struct {
	r     io.Reader
	after int
	err   error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.after <= 0 {
		return 0, f.err
	}
	if len(p) > f.after {
		p = p[:f.after]
	}
	n, err := f.r.Read(p)
	f.after -= n
	return n, err
}

// Оборвалось чтение (сеть, расшифровка) — это не приговор копии от стратегии:
// она отдаёт ошибку, а что это было, решает ядро.
func TestValidateReportsReadFailureAsError(t *testing.T) {
	artifact := produce(t, NewWithSnapshotter(&copySnapshotter{}), makeInfobase(t))
	readErr := errors.New("соединение с назначением оборвалось")
	_, err := validate(t, &failingReader{r: bytes.NewReader(artifact), after: len(artifact) / 2, err: readErr})
	if !errors.Is(err, readErr) {
		t.Fatalf("ошибка чтения потерялась: %v", err)
	}
}

// ── Restore ──────────────────────────────────────────────────────────────

func restore(t *testing.T, artifact []byte, target, mode string) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "artifact.tar")
	putFile(t, path, artifact)
	_, err := NewWithSnapshotter(&copySnapshotter{}).Restore(
		context.Background(), sdk.ConnectionInfo{}, sdk.ArtifactSource{LocalPath: path}, target, mode)
	return err
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestRestoreIntoNewDirectory(t *testing.T) {
	artifact := produce(t, NewWithSnapshotter(&copySnapshotter{}), makeInfobase(t))
	target := filepath.Join(t.TempDir(), "Восстановленная")

	if err := restore(t, artifact, target, sdk.ModeSafeNewInstance); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readFile(t, filepath.Join(target, DatabaseFile)), infobaseBytes(3, 0xAB)) {
		t.Fatal("восстановленная база не совпадает с исходной")
	}
	if string(readFile(t, filepath.Join(target, "1Cv8Log", "1Cv8.lgf"))) != "словарь журнала" {
		t.Fatal("журнал регистрации не восстановлен")
	}
	if _, err := os.Stat(filepath.Join(target, "DoNotCopy.txt")); err == nil {
		t.Fatal("на новом месте появился DoNotCopy.txt — копия выдаст себя за оригинал")
	}
	// Временный каталог распаковки не должен оставаться рядом с целью.
	siblings, _ := os.ReadDir(filepath.Dir(target))
	if len(siblings) != 1 {
		t.Fatalf("рядом с целью остался мусор: %v", siblings)
	}
}

func TestRestoreRefusesOccupiedDirectoryWithoutOverwrite(t *testing.T) {
	artifact := produce(t, NewWithSnapshotter(&copySnapshotter{}), makeInfobase(t))
	target := filepath.Join(t.TempDir(), "Занято")
	putFile(t, filepath.Join(target, DatabaseFile), infobaseBytes(2, 0x11))

	err := restore(t, artifact, target, sdk.ModeSafeNewInstance)
	if !errors.Is(err, ErrTargetOccupied) {
		t.Fatalf("занятый каталог затёрт без флага: %v", err)
	}
	if !bytes.Equal(readFile(t, filepath.Join(target, DatabaseFile)), infobaseBytes(2, 0x11)) {
		t.Fatal("прежняя база изменилась после отказа")
	}
}

// Откат на место: база из копии, но журнал регистрации и DoNotCopy.txt цели —
// свои. Журнал новее копии, замена стёрла бы записи после момента снятия.
func TestRestoreOverwriteReplacesBaseButKeepsHistory(t *testing.T) {
	artifact := produce(t, NewWithSnapshotter(&copySnapshotter{}), makeInfobase(t))
	target := filepath.Join(t.TempDir(), "DemoTrd")
	putFile(t, filepath.Join(target, DatabaseFile), infobaseBytes(4, 0x22))
	putFile(t, filepath.Join(target, "DoNotCopy.txt"), []byte("свой идентификатор"))
	putFile(t, filepath.Join(target, "1Cv8Log", "20260810000000.lgp"), []byte("журнал за неделю + записи после копии"))
	putFile(t, filepath.Join(target, ".archikon-id"), []byte(`{"native_id":"вытесненный"}`))

	if err := restore(t, artifact, target, sdk.ModeDestructiveOverwrite); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(readFile(t, filepath.Join(target, DatabaseFile)), infobaseBytes(3, 0xAB)) {
		t.Fatal("база не заменена копией")
	}
	if string(readFile(t, filepath.Join(target, "DoNotCopy.txt"))) != "свой идентификатор" {
		t.Fatal("DoNotCopy.txt цели тронут")
	}
	if string(readFile(t, filepath.Join(target, "1Cv8Log", "20260810000000.lgp"))) != "журнал за неделю + записи после копии" {
		t.Fatal("журнал регистрации откатился вместе с базой — записи после копии потеряны")
	}
	if string(readFile(t, filepath.Join(target, "1Cv8Log", "1Cv8.lgf"))) != "словарь журнала" {
		t.Fatal("недостающий файл журнала не доложен из копии")
	}
	// Метка — идентичность данных, а данные теперь из копии: метка вытесненного
	// источника остаться не может, иначе сканер припишет базу ему.
	if !strings.Contains(string(readFile(t, filepath.Join(target, ".archikon-id"))), "src-1") {
		t.Fatal("метка вытесненного источника пережила затирание")
	}
	if _, err := os.Stat(filepath.Join(target, DatabaseFile+".archikon-old")); err == nil {
		t.Fatal("отодвинутая прежняя база не убрана")
	}
}

// Битая копия не должна тронуть живую базу ни на байт.
func TestRestoreOfBrokenCopyLeavesTargetIntact(t *testing.T) {
	broken := craft(t, map[string][]byte{"1Cv8.1CD": infobaseBytes(3, 1)[:testPageSize]})
	target := filepath.Join(t.TempDir(), "DemoTrd")
	putFile(t, filepath.Join(target, DatabaseFile), infobaseBytes(2, 0x33))

	if err := restore(t, broken, target, sdk.ModeDestructiveOverwrite); err == nil {
		t.Fatal("битая копия восстановлена")
	}
	if !bytes.Equal(readFile(t, filepath.Join(target, DatabaseFile)), infobaseBytes(2, 0x33)) {
		t.Fatal("живая база испорчена восстановлением из битой копии")
	}
}

// Пользователей не выгоняем (инв. 17): открытая база — отказ, а не подмена
// файла из-под работающих сеансов.
func TestRestoreOverwriteRefusesOpenInfobase(t *testing.T) {
	if goruntime.GOOS != "windows" {
		t.Skip("занятость файла блокирует перенос только в Windows")
	}
	artifact := produce(t, NewWithSnapshotter(&copySnapshotter{}), makeInfobase(t))
	target := filepath.Join(t.TempDir(), "DemoTrd")
	putFile(t, filepath.Join(target, DatabaseFile), infobaseBytes(2, 0x44))

	held, err := os.Open(filepath.Join(target, DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	err = restore(t, artifact, target, sdk.ModeDestructiveOverwrite)
	if !errors.Is(err, ErrInfobaseInUse) {
		t.Fatalf("открытая база затёрта: %v", err)
	}
	held.Close()
	if !bytes.Equal(readFile(t, filepath.Join(target, DatabaseFile)), infobaseBytes(2, 0x44)) {
		t.Fatal("открытая база изменилась")
	}
}

func TestRestoreRejectsRelativeAndNetworkTargets(t *testing.T) {
	artifact := produce(t, NewWithSnapshotter(&copySnapshotter{}), makeInfobase(t))
	for _, target := range []string{"relative\\dir", `\\fs\share\buh`} {
		if err := restore(t, artifact, target, sdk.ModeSafeNewInstance); err == nil {
			t.Fatalf("%s: восстановление принято", target)
		}
	}
}

// ── Заголовок ────────────────────────────────────────────────────────────

func TestHeaderLayout(t *testing.T) {
	h, err := ReadHeader(bytes.NewReader(infobaseBytes(3, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if h.Pages != 3 || h.PageSize != testPageSize || h.Version != [4]byte{8, 3, 8, 0} {
		t.Fatalf("заголовок разобран неверно: %s", h)
	}
	if err := h.CheckSize(3 * testPageSize); err != nil {
		t.Fatal(err)
	}
	if err := h.CheckSize(3*testPageSize - 1); !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("недостача байта не замечена: %v", err)
	}
	if _, err := ReadHeader(strings.NewReader("1CDBMSV8")); !errors.Is(err, ErrNotInfobase) {
		t.Fatalf("обрубок заголовка принят: %v", err)
	}
}
