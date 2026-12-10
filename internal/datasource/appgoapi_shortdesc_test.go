package datasource

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prefeitura-rio/app-catalogo/internal/clients"
	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

// Os três mapeamentos cortavam o resumo em 300 bytes com shortDesc[:300]. Texto longo
// cujo byte 300 cai no meio de um caractere de 2 bytes ("ç" = 0xc3 0xa7) saía com
// UTF-8 inválido, e o Postgres recusava o lote inteiro (SQLSTATE 22021).

// longAccented tem 299 letras ASCII seguidas de "ção": o "ç" começa no byte 299 e o
// byte 300 é o seu segundo byte.
func longAccented() string {
	return strings.Repeat("a", 299) + "ção"
}

func assertValidShortDesc(t *testing.T, got string) {
	t.Helper()
	if !utf8.ValidString(got) {
		t.Fatalf("short_desc com UTF-8 inválido: termina em %x", []byte(got[len(got)-2:]))
	}
	if len(got) > models.ShortDescMaxBytes {
		t.Errorf("short_desc com %d bytes, limite %d", len(got), models.ShortDescMaxBytes)
	}
	if n := utf8.RuneCountInString(got); n > models.ShortDescMaxBytes {
		t.Errorf("short_desc com %d caracteres, limite %d", n, models.ShortDescMaxBytes)
	}
	if want := strings.Repeat("a", 299); got != want {
		t.Errorf("short_desc = %q, quer as 299 letras sem o \"ç\" partido", got)
	}
}

func TestMapCourse_ShortDescNaoPartePartirCaractere(t *testing.T) {
	t.Run("target_audience", func(t *testing.T) {
		item := mapCourse(clients.Course{ID: "1", TargetAudience: longAccented()})
		assertValidShortDesc(t, item.ShortDesc)
	})
	t.Run("description como reserva", func(t *testing.T) {
		item := mapCourse(clients.Course{ID: "2", Description: longAccented()})
		assertValidShortDesc(t, item.ShortDesc)
	})
}

func TestMapJob_ShortDescNaoPartePartirCaractere(t *testing.T) {
	item := mapJob(clients.Job{ID: "3", Description: longAccented()})
	assertValidShortDesc(t, item.ShortDesc)
}

func TestMapMEI_ShortDescNaoPartePartirCaractere(t *testing.T) {
	item := mapMEI(clients.MEIOpportunity{ID: "4", Description: longAccented()})
	assertValidShortDesc(t, item.ShortDesc)
}

// O texto curto, e o longo cujo corte já cai na fronteira de um caractere, não mudam:
// o sync não reescreve resumos que já estavam corretos.
func TestMapShortDesc_PreservaTextoQueJaCabe(t *testing.T) {
	short := "Curso de culinária básica"
	if got := mapCourse(clients.Course{ID: "5", TargetAudience: short}).ShortDesc; got != short {
		t.Errorf("curso curto: short_desc = %q, quer %q", got, short)
	}
	if got := mapJob(clients.Job{ID: "6", Description: short}).ShortDesc; got != short {
		t.Errorf("vaga curta: short_desc = %q, quer %q", got, short)
	}
	if got := mapMEI(clients.MEIOpportunity{ID: "7", Description: short}).ShortDesc; got != short {
		t.Errorf("MEI curto: short_desc = %q, quer %q", got, short)
	}

	// 298 letras + "ção": o corte em 300 bytes cai depois do "ç" (bytes 298-299).
	boundary := strings.Repeat("a", 298) + "ção"
	want := strings.Repeat("a", 298) + "ç"
	if got := mapCourse(clients.Course{ID: "8", TargetAudience: boundary}).ShortDesc; got != want {
		t.Errorf("corte na fronteira: short_desc = %q, quer %q", got, want)
	}
}
