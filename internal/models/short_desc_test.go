package models

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateShortDesc(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"vazio", "", ""},
		{"curto", "Curso de culinária", "Curso de culinária"},
		{"exatamente no limite", strings.Repeat("a", 300), strings.Repeat("a", 300)},
		{"ASCII acima do limite", strings.Repeat("a", 400), strings.Repeat("a", 300)},
		{
			"2 bytes partido: recua até o início do caractere",
			strings.Repeat("a", 299) + "ção",
			strings.Repeat("a", 299),
		},
		{
			"2 bytes inteiro no limite",
			strings.Repeat("a", 298) + "ção",
			strings.Repeat("a", 298) + "ç",
		},
		{
			"3 bytes partido (€ = e2 82 ac): recua dois bytes",
			strings.Repeat("a", 299) + "€uro",
			strings.Repeat("a", 299),
		},
		{
			"4 bytes partido (emoji): recua três bytes",
			strings.Repeat("a", 298) + "😀 fim",
			strings.Repeat("a", 298),
		},
		{
			"4 bytes inteiro no limite",
			strings.Repeat("a", 296) + "😀 fim",
			strings.Repeat("a", 296) + "😀",
		},
		{
			"só caracteres de 2 bytes: 150 inteiros",
			strings.Repeat("ã", 200),
			strings.Repeat("ã", 150),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TruncateShortDesc(tc.in)
			if got != tc.want {
				t.Errorf("TruncateShortDesc = %q (%d bytes), quer %q (%d bytes)", got, len(got), tc.want, len(tc.want))
			}
			if !utf8.ValidString(got) {
				t.Errorf("resultado com UTF-8 inválido: %x", []byte(got))
			}
			if len(got) > ShortDescMaxBytes {
				t.Errorf("resultado com %d bytes, limite %d", len(got), ShortDescMaxBytes)
			}
		})
	}
}
