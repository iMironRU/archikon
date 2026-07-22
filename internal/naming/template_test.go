package naming

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var testFields = Fields{
	Base:     `Бухгалтерия ООО "Ромашка" (тест)`,
	Host:     "SRV-1C",
	Engine:   "mssql",
	Class:    "physical",
	Policy:   "Классика",
	NativeID: "4a1102cd-1111-2222-3333-444455556666",
	PointID:  "8f3b9a12-62b1-4c44-b67c-90141f215d22",
	Seq:      1,
	At:       time.Date(2026, 7, 14, 3, 0, 12, 0, time.UTC),
}

func TestValidateTemplate(t *testing.T) {
	cases := []struct {
		name string
		tmpl string
		want error
	}{
		{"читаемый пресет", PresetReadable, nil},
		{"подробный пресет", PresetVerbose, nil},
		{"машинный пресет", PresetMachine, nil},
		{"пустой", "  ", ErrEmptyTemplate},
		{"без гаранта уникальности", "{base}_{date}_{time}", ErrNotUnique},
		{"только литералы", "backup", ErrNotUnique},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := ValidateTemplate(c.tmpl); !errors.Is(err, c.want) {
				t.Fatalf("ValidateTemplate(%q) = %v, ожидалось %v", c.tmpl, err, c.want)
			}
		})
	}
}

func TestValidateTemplateUnknownToken(t *testing.T) {
	err := ValidateTemplate("{base}_{weekday}_{short}")
	var unknown *UnknownTokenError
	if !errors.As(err, &unknown) {
		t.Fatalf("ожидалась UnknownTokenError, получено %v", err)
	}
	if unknown.Token != "{weekday}" {
		t.Fatalf("токен = %q, ожидался {weekday}", unknown.Token)
	}
}

func TestRenderNameReadable(t *testing.T) {
	got, err := RenderName(PresetReadable, testFields)
	if err != nil {
		t.Fatal(err)
	}
	const want = "Бухгалтерия_ООО_Ромашка_тест_20260714_0300_8f3b9a12"
	if got != want {
		t.Fatalf("имя = %q, ожидалось %q", got, want)
	}
}

func TestRenderNameTranslit(t *testing.T) {
	f := testFields
	f.Translit = true
	got, err := RenderName(PresetVerbose, f)
	if err != nil {
		t.Fatal(err)
	}
	const want = "SRV-1C_Buhgalteriya_OOO_Romashka_test_mssql_20260714_0300_8f3b9a12"
	if got != want {
		t.Fatalf("имя = %q, ожидалось %q", got, want)
	}
}

func TestRenderNameMachine(t *testing.T) {
	got, err := RenderName(PresetMachine, testFields)
	if err != nil {
		t.Fatal(err)
	}
	if got != testFields.PointID {
		t.Fatalf("имя = %q, ожидался point_id", got)
	}
}

func TestRenderNameRejectsInvalidTemplate(t *testing.T) {
	if _, err := RenderName("{base}_{date}", testFields); !errors.Is(err, ErrNotUnique) {
		t.Fatalf("рендер невалидного шаблона прошёл: %v", err)
	}
}

func TestArtifactKeyStructure(t *testing.T) {
	key, err := ArtifactKey(PresetReadable, testFields)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := SourcesPrefix + testFields.NativeID + "/"
	if !strings.HasPrefix(key, wantPrefix) {
		t.Fatalf("ключ %q не начинается с машинного префикса %q", key, wantPrefix)
	}
	if !strings.HasSuffix(key, ArtifactExt) {
		t.Fatalf("ключ %q без расширения %s", key, ArtifactExt)
	}
}

func TestArtifactKeyRespectsMaxLen(t *testing.T) {
	f := testFields
	f.Base = strings.Repeat("Длинное имя базы ", 20)
	key, err := ArtifactKey(PresetVerbose, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(key) > MaxKeyLen {
		t.Fatalf("длина ключа %d > лимита %d: %q", len(key), MaxKeyLen, key)
	}
	if !strings.HasPrefix(key, SourcesPrefix+f.NativeID+"/") {
		t.Fatalf("обрезка съела машинный префикс: %q", key)
	}
	if !strings.HasSuffix(key, ArtifactExt) {
		t.Fatalf("обрезка съела расширение: %q", key)
	}
}

// Ключ привязан к point_id: два прогона с одинаковыми полями дают один ключ,
// разные точки в ту же минуту — разные (иначе ручной запуск затрёт копию).
func TestArtifactKeyUniquePerPoint(t *testing.T) {
	a, err := ArtifactKey(PresetReadable, testFields)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ArtifactKey(PresetReadable, testFields)
	if err != nil {
		t.Fatal(err)
	}
	if a != again {
		t.Fatalf("ключ недетерминирован: %q ≠ %q", a, again)
	}

	other := testFields
	other.PointID = "1c0de123-62b1-4c44-b67c-90141f215d22"
	b, err := ArtifactKey(PresetReadable, other)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("две точки в одну минуту получили один ключ: %q", a)
	}
}

func TestMetaKeyIsArtifactCompanion(t *testing.T) {
	key, err := ArtifactKey(PresetReadable, testFields)
	if err != nil {
		t.Fatal(err)
	}
	meta := MetaKey(key)
	if meta != strings.TrimSuffix(key, ArtifactExt)+MetaExt {
		t.Fatalf("спутник %q не наследует имя артефакта %q", meta, key)
	}
}

func TestAttemptKey(t *testing.T) {
	got := AttemptKey("sources/abc/База_20260714_0300_a1b2.bin", 2)
	const want = "sources/abc/База_20260714_0300_a1b2-attempt-2.bin"
	if got != want {
		t.Fatalf("ключ попытки = %q, ожидался %q", got, want)
	}
}

func TestSelfBackupKeyHasNoOperatorTemplate(t *testing.T) {
	got := SelfBackupKey(time.Date(2026, 7, 14, 3, 0, 12, 0, time.UTC))
	const want = SelfPrefix + "20260714T030012Z.selfbackup"
	if got != want {
		t.Fatalf("ключ самобэкапа = %q, ожидался %q", got, want)
	}
}
