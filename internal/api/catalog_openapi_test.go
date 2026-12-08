package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

func TestContratoDetalhePublico_ProjecaoCatalogo(t *testing.T) {
	operation, schema := loadPublicCatalogContract(t, "../../openapi.yaml")
	_, generated := loadPublicCatalogContract(t, "../../docs/openapi-v3.json")

	if operation.Security == nil || len(*operation.Security) != 0 {
		t.Error("o detalhe público deve declarar acesso sem autenticação")
	}
	wantFields := slices.Sorted(maps.Keys(generated.Properties))
	if got := slices.Sorted(maps.Keys(schema.Properties)); !slices.Equal(got, wantFields) {
		t.Fatalf("propriedades no YAML: %v; no contrato gerado: %v", got, wantFields)
	}
	for _, field := range wantFields {
		got, want := schema.Properties[field].Value, generated.Properties[field].Value
		if !reflect.DeepEqual(got.Type, want.Type) || !reflect.DeepEqual(got.Enum, want.Enum) {
			t.Errorf("%s: tipo ou enum no YAML diverge do contrato gerado", field)
		}
		if want.Items != nil && (got.Items == nil || !reflect.DeepEqual(got.Items.Value.Type, want.Items.Value.Type)) {
			t.Errorf("%s: tipo dos elementos no YAML diverge do contrato gerado", field)
		}
	}

	item := models.ToPublicCatalogItem(&models.CatalogItem{
		ExternalID: "servico-de-teste",
		Title:      "Serviço de teste",
		Source:     models.SourceSalesForce,
		Type:       models.TypeService,
		Status:     models.StatusActive,
	})
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if err := schema.VisitJSON(body); err != nil {
		t.Fatalf("resposta pública com os campos opcionais omitidos: %v", err)
	}
	if got, want := slices.Sorted(slices.Values(schema.Required)), slices.Sorted(maps.Keys(body)); !slices.Equal(got, want) {
		t.Errorf("campos obrigatórios no YAML: %v; campos sempre serializados: %v", got, want)
	}
	for _, field := range []string{"source_data", "target_audience", "source_updated_at"} {
		withInternalField := maps.Clone(body)
		withInternalField[field] = "dado interno de teste"
		if err := schema.VisitJSON(withInternalField); err == nil {
			t.Errorf("schema público aceita o campo interno %q", field)
		}
	}
}

func loadPublicCatalogContract(t *testing.T, path string) (*openapi3.Operation, *openapi3.Schema) {
	t.Helper()
	const route = "/api/public/catalog/{id}"
	doc, err := openapi3.NewLoader().LoadFromFile(path)
	if err != nil {
		t.Fatalf("falha ao carregar %s: %v", path, err)
	}
	item := doc.Paths.Value(route)
	if item == nil || item.Get == nil || item.Get.Responses == nil {
		t.Fatalf("%s: GET %s sem respostas", path, route)
	}
	response := item.Get.Responses.Status(http.StatusOK)
	if response == nil || response.Value == nil {
		t.Fatalf("%s: GET %s sem resposta 200", path, route)
	}
	media := response.Value.Content.Get("application/json")
	if media == nil || media.Schema == nil || media.Schema.Value == nil {
		t.Fatalf("%s: GET %s sem schema JSON na resposta 200", path, route)
	}
	return item.Get, media.Schema.Value
}
