package query

import "testing"

func TestParseScope(t *testing.T) {
	cases := []struct {
		name        string
		query       string
		text        string
		restriction string
		supported   bool
	}{
		// Sem aspas nem exclusão: nada restringe e o texto é o de q, como antes.
		{"vazia", "", "", "", true},
		{"só termos", "praia limpa", "praia limpa", "", true},
		{"espaços de q preservados", "  praia   limpa ", "  praia   limpa ", "", true},
		{"or não restringe", "cras or creas", "cras or creas", "", true},
		{"hífen no meio da palavra não é exclusão", "habite-se", "habite-se", "", true},
		{"hífen no meio entre dígitos", "2-via e-mail", "2-via e-mail", "", true},
		{"pontuação comum numa palavra solta", "emprego, vaga? -estagio.", "emprego, vaga?", "-estagio.", true},

		// Exclusão.
		{"exclusão do contrato", "emprego -estagio", "emprego", "-estagio", true},
		{"exclusão no começo", "-estagio emprego", "emprego", "-estagio", true},
		{"várias exclusões", "emprego -estagio -jovem", "emprego", "-estagio -jovem", true},
		{"exclusão com maiúscula e acento", "Emprego -Estágio", "Emprego", "-Estágio", true},
		{"exclusão de palavra com hífen", "vaga -habite-se", "vaga", "-habite-se", true},
		{"só exclusão", "-estagio", "", "-estagio", true},
		{"espaços normalizados", "  emprego   -estagio ", "emprego", "-estagio", true},
		{"exclusão de frase", `emprego -"vaga de estagio"`, "emprego", `-"vaga de estagio"`, true},

		// Frase.
		{"frase do contrato", `"assistente social"`, "assistente social", `"assistente social"`, true},
		{"frase com termo solto", `emprego "assistente social"`, "emprego assistente social", `"assistente social"`, true},
		{"frase e exclusão", `"assistente social" -estagio`, "assistente social", `"assistente social" -estagio`, true},
		{"espaços dentro da frase normalizados", `"assistente   social"`, "assistente social", `"assistente social"`, true},
		{"frase seguida de termo", `"assistente social" vaga`, "assistente social vaga", `"assistente social"`, true},

		// or: cada grupo contribui com as suas partes restritivas, e um grupo só
		// de termos soltos libera a restrição inteira (o FTS o casaria sozinho).
		{"or entre frases", `"assistente social" or "serviço social"`, "assistente social serviço social", `"assistente social" or "serviço social"`, true},
		{"or entre exclusões", "-estagio or -jovem", "", "-estagio or -jovem", true},
		{"or com ramo solto libera tudo", "emprego -estagio or vaga", "emprego vaga", "", true},
		{"or maiúsculo", `"assistente social" OR "serviço social"`, "assistente social serviço social", `"assistente social" or "serviço social"`, true},
		{"or misto no ramo", `emprego -estagio or "serviço social" -x`, "emprego serviço social", `-estagio or "serviço social" -x`, true},

		// Fora do subconjunto: quem chama usa a busca só FTS.
		{"hífen no fim", "emprego -", "", "", false},
		{"hífen solto: o Postgres exclui o termo seguinte", "emprego - estagio", "", "", false},
		{"hífen solto antes do termo", "emprego - -x", "", "", false},
		{"exclusão dupla", "emprego --estagio", "", "", false},
		{"aspas sem fechar", `emprego "assistente social`, "", "", false},
		{"aspas vazias", `emprego "" -x`, "", "", false},
		{"aspas só com espaço", `emprego " " -x`, "", "", false},
		{"texto colado depois das aspas", `"assistente social"vaga -x`, "", "", false},
		{"aspas no meio da palavra", `emprego vaga"x" -y`, "", "", false},
		{"pontuação de operador numa palavra", "emprego|vaga -estagio", "", "", false},
		{"parênteses", "(emprego) -estagio", "", "", false},
		{"exclusão escondida numa palavra solta", "a|-b -estagio", "", "", false},
		{"exclusão escondida sem outro operador", "a|-b", "", "", false},
		{"exclusão depois de parêntese", "(a)-b", "", "", false},
		{"hífen colado depois de pontuação aceita", "a,-b", "a,-b", "", true},
		{"aspas simples", "d'agua -estagio", "", "", false},
		{"dois pontos", "emprego:A -estagio", "", "", false},
		{"or no começo", "or emprego -estagio", "", "", false},
		{"or no fim", "emprego -estagio or", "", "", false},
		{"or repetido", "emprego or or vaga -estagio", "", "", false},
		{"só aspas", `"`, "", "", false},
		{"só hífen", "-", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseScope(tc.query)
			if got.Supported != tc.supported {
				t.Fatalf("ParseScope(%q).Supported = %v, esperado %v", tc.query, got.Supported, tc.supported)
			}
			if got.Text != tc.text || got.Restriction != tc.restriction {
				t.Fatalf("ParseScope(%q) = {Text: %q, Restriction: %q}, esperado {Text: %q, Restriction: %q}",
					tc.query, got.Text, got.Restriction, tc.text, tc.restriction)
			}
		})
	}
}

// A restrição que o repositório lê da query expandida (req.Q) é a mesma que o
// serviço lê da original: a expansão de sinônimos preserva a sintaxe explícita e,
// sem ela, só acrescenta ramos de termos soltos, que não restringem.
func TestParseScope_SameOnExpandedQuery(t *testing.T) {
	for _, q := range []string{
		"emprego -estagio",
		`"assistente social"`,
		`cras "centro de referência" -creas`,
		"cras or creas",
		"cras",
		"rg -endereço",
	} {
		original := ParseScope(q)
		expanded := ParseScope(Expand(q))
		if original.Restriction != expanded.Restriction || original.Supported != expanded.Supported {
			t.Errorf("q=%q: original %+v, expandida %+v", q, original, expanded)
		}
	}
}
