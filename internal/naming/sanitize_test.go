package naming

import (
	"strings"
	"testing"
)

func TestSanitize(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		translit bool
		want     string
	}{
		{"пробелы и кавычки", `Бухгалтерия ООО "Ромашка"`, false, "Бухгалтерия_ООО_Ромашка"},
		{"транслитерация", "Бухгалтерия", true, "Buhgalteriya"},
		{"запрещённые windows-символы", `a<b>c:d"e/f\g|h?i*j`, false, "a_b_c_d_e_f_g_h_i_j"},
		{"схлопывание подчёркиваний", "a   b", false, "a_b"},
		{"обрезка по краям", "  _имя_  ", false, "имя"},
		{"хост как есть", "SRV-1C", false, "SRV-1C"},
		{"мягкий знак исчезает", "Соль", true, "Sol"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Sanitize(c.in, c.translit); got != c.want {
				t.Fatalf("Sanitize(%q, %v) = %q, ожидалось %q", c.in, c.translit, got, c.want)
			}
		})
	}
}

func TestSanitizeTruncatesToComponentLimit(t *testing.T) {
	got := Sanitize(strings.Repeat("я", 100), false)
	if n := len([]rune(got)); n > MaxComponentLen {
		t.Fatalf("длина %d > лимита %d", n, MaxComponentLen)
	}
}

func TestSanitizeNeverLeavesPathSeparators(t *testing.T) {
	got := Sanitize(`../../etc/passwd`, false)
	if strings.ContainsAny(got, `/\`) {
		t.Fatalf("разделители пути уцелели: %q", got)
	}
	if strings.HasPrefix(got, ".") {
		t.Fatalf("имя начинается с точки: %q", got)
	}
}
