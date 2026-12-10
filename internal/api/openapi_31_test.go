package api

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"testing"

	"github.com/prefeitura-rio/app-catalogo/internal/api/openapicheck"
)

// O openapi.yaml declara openapi 3.1.0. Nessa versão não existe `nullable`: o
// nulo entra em `type: ["string", "null"]`, e um validador 3.1 recusa o null de
// um campo que só traz `nullable: true`.
func TestContratoYAML_SemNullableDoOpenAPI30(t *testing.T) {
	doc := openapicheck.Load(t, "../../openapi.yaml")
	if found := doc.NullableKeywords(); len(found) > 0 {
		t.Errorf("`nullable` não existe no OpenAPI 3.1; use type: [\"<tipo>\", \"null\"] em:\n%v", found)
	}
}

// Toda rota que exige JWT responde 401 ao token ausente, forjado ou malformado;
// o contrato precisa declarar esse 401 e o corpo real precisa validar contra ele.
func TestContratoYAML_401DasRotasAutenticadas(t *testing.T) {
	f := newRouterFixture(t)
	doc := openapicheck.Load(t, "../../openapi.yaml")

	routes := []struct{ method, path, route string }{
		{http.MethodGet, "/api/v1/search?q=iptu", "/api/v1/search"},
		{http.MethodGet, "/api/v1/recommendations", "/api/v1/recommendations"},
		{http.MethodGet, "/api/v1/catalog/" + itemID, "/api/v1/catalog/{id}"},
		{http.MethodGet, "/api/v1/admin/sync/status", "/api/v1/admin/sync/status"},
		{http.MethodPost, "/api/v1/admin/sync/trigger", "/api/v1/admin/sync/trigger"},
	}
	for _, rt := range routes {
		for name, token := range map[string]string{"sem token": "", "token forjado": forgedAdminToken(), "token malformado": "nao-e-um-jwt"} {
			w := f.do(rt.method, rt.path, token)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s %s (%s): esperado 401, obtido %d", rt.method, rt.path, name, w.Code)
				continue
			}
			doc.ValidateResponse(t, rt.method, rt.route, "401", w.Body.Bytes())
		}
	}
}

// A busca pública não tem autenticação, então o contrato dela não declara 401.
func TestContratoYAML_BuscaPublicaSem401(t *testing.T) {
	doc := openapicheck.Load(t, "../../openapi.yaml")
	if doc.HasResponse(http.MethodGet, "/api/public/search", "401") {
		t.Error("GET /api/public/search não exige token e não deve declarar 401")
	}
}

// docs/openapi-v3.json sai do swag. A busca autenticada e a pública são o mesmo
// handler com duas anotações; só a autenticada documenta o 401, e as duas
// precisam manter os mesmos parâmetros.
func TestContratoGerado_401SoNaBuscaAutenticada(t *testing.T) {
	raw, err := os.ReadFile("../../docs/openapi-v3.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Parameters []json.RawMessage          `json:"parameters"`
			Responses  map[string]json.RawMessage `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	authenticated := spec.Paths["/api/v1/search"]["get"]
	public := spec.Paths["/api/public/search"]["get"]

	if _, ok := authenticated.Responses["401"]; !ok {
		t.Error("GET /api/v1/search deve documentar o 401")
	}
	if _, ok := public.Responses["401"]; ok {
		t.Error("GET /api/public/search não deve documentar o 401")
	}
	if len(authenticated.Parameters) == 0 {
		t.Fatal("GET /api/v1/search sem parâmetros no contrato gerado")
	}
	if !reflect.DeepEqual(authenticated.Parameters, public.Parameters) {
		t.Error("as anotações das duas buscas divergem nos parâmetros: mantenha as duas iguais")
	}
}
