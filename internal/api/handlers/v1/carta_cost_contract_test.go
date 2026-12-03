package v1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"testing"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

// Chaves de data.info que o /carta expõe. É o contrato com os consumidores:
// costValueText entra (aditivo); costNotes e serviceDeadlineNotes saíram.
var cartaInfoContractKeys = []string{
	"cost", "costValue", "costValueText", "fullDescription",
	"isFree", "serviceDeadline", "summary", "targetAudience",
}

// source_data legado (banco ainda sem o full sync) e já no formato novo.
const (
	legacySourceData = `{"slug":"alvara","name":"Alvará","info":{"summary":"s","cost":"Pago","costValue":25.5,` +
		`"costNotes":"obs custo","serviceDeadlineNotes":"obs prazo","isFree":false,"serviceDeadline":"5 dias"}}`
	textSourceData = `{"slug":"darm","name":"DARM","info":{"summary":"s","cost":"Pago","costValue":null,` +
		`"costValueText":"Pagamento de DARM","isFree":false}}`
)

func infoOf(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var detail struct {
		Info map[string]any `json:"info"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("resposta inválida: %v (%s)", err, raw)
	}
	if detail.Info == nil {
		t.Fatalf("data.info ausente: %s", raw)
	}
	return detail.Info
}

func assertInfoContract(t *testing.T, info map[string]any) {
	t.Helper()
	got := make([]string, 0, len(info))
	for k := range info {
		got = append(got, k)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, cartaInfoContractKeys) {
		t.Fatalf("chaves de data.info = %v, want %v", got, cartaInfoContractKeys)
	}
}

// Os três endpoints que devolvem o detalhe completo passam pelo struct tipado:
// costValueText sempre sai (null quando ausente), costNotes/serviceDeadlineNotes
// nunca saem, mesmo que o source_data legado ainda as guarde, e costValue
// mantém o tipo numérico/null.
func TestCartaHandler_ServiceDetailCostContract(t *testing.T) {
	store := &stubCartaStore{
		details:     map[string]json.RawMessage{"alvara": json.RawMessage(legacySourceData), "darm": json.RawMessage(textSourceData)},
		bySici:      map[string][]json.RawMessage{"1552": {json.RawMessage(legacySourceData), json.RawMessage(textSourceData)}},
		allServices: []json.RawMessage{json.RawMessage(legacySourceData), json.RawMessage(textSourceData)},
		allMeta:     models.CartaMeta{},
	}
	r := setupCartaRouter(newCartaHandler(store))

	get := func(path string) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}

	check := func(t *testing.T, legacy, text map[string]any) {
		t.Helper()
		assertInfoContract(t, legacy)
		assertInfoContract(t, text)

		if v, ok := legacy["costValueText"]; !ok || v != nil {
			t.Errorf("legado: costValueText deveria ser null: %v", legacy)
		}
		if legacy["costValue"] != 25.5 || legacy["cost"] != "Pago" || legacy["isFree"] != false {
			t.Errorf("legado: custo numérico alterado: %v", legacy)
		}
		if legacy["serviceDeadline"] != "5 dias" {
			t.Errorf("legado: serviceDeadline alterado: %v", legacy)
		}

		if text["costValueText"] != "Pagamento de DARM" {
			t.Errorf("texto: costValueText=%v", text["costValueText"])
		}
		if v, ok := text["costValue"]; !ok || v != nil {
			t.Errorf("texto: costValue deveria ser null: %v", text)
		}
	}

	t.Run("GET /services/:slug", func(t *testing.T) {
		var a, b struct{ Data json.RawMessage }
		_ = json.Unmarshal(get("/api/public/services/alvara"), &a)
		_ = json.Unmarshal(get("/api/public/services/darm"), &b)
		check(t, infoOf(t, a.Data), infoOf(t, b.Data))
	})

	for name, path := range map[string]string{
		"GET /org-units/:siciCode/services": "/api/public/org-units/1552/services",
		"GET /services":                     "/api/public/services",
	} {
		t.Run(name, func(t *testing.T) {
			var body struct{ Data []json.RawMessage }
			if err := json.Unmarshal(get(path), &body); err != nil || len(body.Data) != 2 {
				t.Fatalf("data=%d err=%v", len(body.Data), err)
			}
			check(t, infoOf(t, body.Data[0]), infoOf(t, body.Data[1]))
		})
	}
}
