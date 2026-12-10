package v1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// DEV-575: faixa_salarial só aceita os valores do contrato; um valor inventado
// responde 400 sem chegar ao serviço, nos dois endpoints de busca.
func TestFaixaSalarialInvalida_Responde400SemChamarServico(t *testing.T) {
	for _, route := range typesRoutes()[:2] {
		for _, q := range []string{"faixa_salarial=VALOR-INEXISTENTE-XYZ", "types=job&faixa_salarial=ate-3sm"} {
			t.Run(route.name+"/"+q, func(t *testing.T) {
				code, body, fake := serveTypes(t, route, q)
				if code != http.StatusBadRequest {
					t.Fatalf("status=%d body=%s, want 400", code, body)
				}
				var resp map[string]string
				if err := json.Unmarshal([]byte(body), &resp); err != nil {
					t.Fatalf("corpo não é JSON: %v (%s)", err, body)
				}
				if !strings.Contains(resp["error"], "faixa_salarial") || strings.Contains(resp["error"], "XYZ") {
					t.Fatalf("mensagem inesperada: %q", resp["error"])
				}
				if n := fake.count(); n != 0 {
					t.Fatalf("serviço chamado %d vez(es) com faixa_salarial inválida", n)
				}
			})
		}
	}
}

func TestParseSearchQuery_FiltrosDeCursoEVaga(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET",
		"/api/public/search?turno=noturno&gratuito=true&regime_contratacao=CLT&modelo_trabalho=hibrido&pcd=false&faixa_salarial=+2-4SM+", nil)

	req, err := parseSearchQuery(c)
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	f := req.Filters
	if f.Turno != "noturno" || f.RegimeContratacao != "CLT" || f.ModeloTrabalho != "hibrido" {
		t.Errorf("filtros de texto: %+v", f)
	}
	if f.FaixaSalarial != "2-4sm" {
		t.Errorf("faixa_salarial = %q, want 2-4sm", f.FaixaSalarial)
	}
	if f.PCD == nil || *f.PCD {
		t.Errorf("pcd = %v, want false", f.PCD)
	}
	if f.Gratuito == nil || !*f.Gratuito {
		t.Errorf("gratuito = %v, want true", f.Gratuito)
	}
}

// DEV-1112: gratuito e pcd são booleanos do contrato. Um valor que não seja
// true nem false (1, sim, yes...) era lido como false, e gratuito=1 passava a
// restringir aos cursos pagos; agora responde 400 com o nome do parâmetro, sem
// ecoar a entrada e sem chamar o serviço, nos dois endpoints de busca.
func TestFiltroBooleanoInvalido_Responde400SemChamarServico(t *testing.T) {
	for _, route := range typesRoutes()[:2] {
		for _, param := range []string{"gratuito", "pcd"} {
			for _, value := range []string{"1", "0", "sim", "yes", "nao", "truee", "tru", "2", "null", "on", "t", "f"} {
				q := param + "=" + value
				t.Run(route.name+"/"+q, func(t *testing.T) {
					code, body, fake := serveTypes(t, route, q)
					if code != http.StatusBadRequest {
						t.Fatalf("status=%d body=%s, want 400", code, body)
					}
					var resp map[string]string
					if err := json.Unmarshal([]byte(body), &resp); err != nil {
						t.Fatalf("corpo não é JSON: %v (%s)", err, body)
					}
					msg := resp["error"]
					if !strings.Contains(msg, param) || !strings.Contains(msg, "true") || !strings.Contains(msg, "false") {
						t.Fatalf("mensagem pouco objetiva: %q", msg)
					}
					if strings.Contains(msg, "="+value) || strings.Contains(msg, "'"+value+"'") || strings.Contains(msg, `"`+value+`"`) {
						t.Fatalf("mensagem ecoa a entrada do cliente: %q", msg)
					}
					if n := fake.count(); n != 0 {
						t.Fatalf("serviço chamado %d vez(es) com %s inválido", n, param)
					}
				})
			}
		}
	}
}

// Um valor inválido em um só dos filtros já recusa a busca, também junto de
// filtros válidos e dos outros booleanos corretos.
func TestFiltroBooleanoInvalido_JuntoDeFiltrosValidos(t *testing.T) {
	for _, q := range []string{
		"types=course&gratuito=1&turno=noturno",
		"types=job&pcd=sim&gratuito=true",
		"types=job&gratuito=false&pcd=1&faixa_salarial=2-4sm",
	} {
		t.Run(q, func(t *testing.T) {
			code, body, fake := serveTypes(t, typesRoutes()[1], q)
			if code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s, want 400", code, body)
			}
			if n := fake.count(); n != 0 {
				t.Fatalf("serviço chamado %d vez(es)", n)
			}
		})
	}
}

// Os valores do contrato seguem aceitos, sem diferenciar caixa e ignorando
// espaços nas pontas, e vazio ou ausente é "sem filtro" (nil).
func TestFiltroBooleanoValido_ChegaAoServicoComOValorLido(t *testing.T) {
	gin.SetMode(gin.TestMode)
	valid := []struct {
		query    string
		gratuito *bool
		pcd      *bool
	}{
		{"", nil, nil},
		{"gratuito=&pcd=", nil, nil},
		{"gratuito=%20%20&pcd=%20", nil, nil},
		{"gratuito=true&pcd=false", boolPtr(true), boolPtr(false)},
		{"gratuito=false&pcd=true", boolPtr(false), boolPtr(true)},
		{"gratuito=TRUE&pcd=False", boolPtr(true), boolPtr(false)},
		{"gratuito=%20True%20&pcd=%20FALSE%09", boolPtr(true), boolPtr(false)},
	}
	for _, tc := range valid {
		t.Run(tc.query, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/api/public/search?"+tc.query, nil)
			req, err := parseSearchQuery(c)
			if err != nil {
				t.Fatalf("erro inesperado: %v", err)
			}
			if !samePtr(req.Filters.Gratuito, tc.gratuito) {
				t.Errorf("gratuito = %v, want %v", deref(req.Filters.Gratuito), deref(tc.gratuito))
			}
			if !samePtr(req.Filters.PCD, tc.pcd) {
				t.Errorf("pcd = %v, want %v", deref(req.Filters.PCD), deref(tc.pcd))
			}
		})
	}

	for _, route := range typesRoutes()[:2] {
		t.Run(route.name+"/200", func(t *testing.T) {
			code, body, fake := serveTypes(t, route, "gratuito=TRUE&pcd=false")
			if code != http.StatusOK {
				t.Fatalf("status=%d body=%s, want 200", code, body)
			}
			if n := fake.count(); n != 1 {
				t.Fatalf("serviço chamado %d vez(es), want 1", n)
			}
		})
	}
}

func boolPtr(b bool) *bool { return &b }

func samePtr(got, want *bool) bool {
	if got == nil || want == nil {
		return got == want
	}
	return *got == *want
}

func deref(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}
