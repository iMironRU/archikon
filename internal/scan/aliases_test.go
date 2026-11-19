package scan

import "testing"

// Локальный диск и UNC — разные вещи: у локального пути второй формы нет, и
// выдумывать её нельзя (иначе две разные базы схлопнутся в одну).
func TestPathAliasesLocal(t *testing.T) {
	if got := pathAliases("c:/base1c/колос"); len(got) > 0 {
		t.Fatalf("у локального каталога не должно быть форм: %v", got)
	}
	if got := pathAliases(""); len(got) > 0 {
		t.Fatalf("пустой путь: %v", got)
	}
}

// Разбор форм не должен путать UNC с «диском»: `//server/share` — не `c:/...`.
func TestIsDrivePath(t *testing.T) {
	cases := map[string]bool{
		"c:/base1c/колос":     true,
		"z:/":                 true,
		"//server/share/base": false,
		"/var/lib/1c":         false,
		"c://server/share":    false, // UNC, записанный с «диском»-заглушкой
		"":                    false,
	}
	for path, want := range cases {
		if got := isDrivePath(path); got != want {
			t.Errorf("%q: получено %v, ожидалось %v", path, got, want)
		}
	}
}

func TestSplitDrive(t *testing.T) {
	drive, rest := splitDrive("c:/base1c/колос")
	if drive != "c:" || rest != "/base1c/колос" {
		t.Fatalf("получено %q / %q", drive, rest)
	}
	if drive, _ := splitDrive("//server/share"); drive != "" {
		t.Fatalf("UNC не должен давать диск: %q", drive)
	}
}
