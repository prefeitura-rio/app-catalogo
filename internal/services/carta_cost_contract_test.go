package services

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/prefeitura-rio/app-catalogo/internal/clients"
)

// Payload completo do detalhe como o Salesforce o entrega hoje (custo em texto
// livre). Toda chave de info aqui precisa sobreviver ao decode do client e ao
// MapCartaServiceDetail: o source_data é montado do struct tipado, então uma
// chave nova do upstream que ninguém modelou some em silêncio.
const upstreamTextCostPayload = `{
  "slug": "alvara-darm",
  "name": "Alvará com DARM",
  "articleStatus": "Online",
  "info": {
    "summary": "<p>Resumo</p>",
    "fullDescription": "<p>Descrição</p>",
    "targetAudience": ["Publico_em_geral"],
    "cost": "Pago",
    "costValue": null,
    "costValueText": "Pagamento de DARM",
    "isFree": false,
    "serviceDeadline": "5 dias úteis"
  }
}`

func sourceDataInfo(t *testing.T, payload string) map[string]any {
	t.Helper()
	var d clients.CartaServiceDetail
	if err := json.Unmarshal([]byte(payload), &d); err != nil {
		t.Fatal(err)
	}
	item := MapCartaServiceDetail(&d, "https://prefeitura.rio")
	if item == nil {
		t.Fatal("item nil")
	}
	var raw struct {
		Info map[string]any `json:"info"`
	}
	if err := json.Unmarshal(item.SourceData, &raw); err != nil {
		t.Fatal(err)
	}
	return raw.Info
}

func TestMapCartaServiceDetail_PreservesEveryUpstreamInfoKey(t *testing.T) {
	var upstream struct {
		Info map[string]any `json:"info"`
	}
	if err := json.Unmarshal([]byte(upstreamTextCostPayload), &upstream); err != nil {
		t.Fatal(err)
	}

	got := sourceDataInfo(t, upstreamTextCostPayload)

	keys := func(m map[string]any) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	if !reflect.DeepEqual(keys(got), keys(upstream.Info)) {
		t.Fatalf("chaves de info no source_data = %v, upstream = %v", keys(got), keys(upstream.Info))
	}
	for k, want := range upstream.Info {
		if !reflect.DeepEqual(got[k], want) {
			t.Errorf("info.%s = %v, want %v", k, got[k], want)
		}
	}
}

// O custo numérico (costValueText null) e o gratuito mantêm o shape: as duas
// chaves de valor sempre presentes, uma delas null.
func TestMapCartaServiceDetail_CostValueShapes(t *testing.T) {
	cases := map[string]struct {
		info          string
		wantValue     any
		wantValueText any
	}{
		"numérico": {`{"cost":"Pago","costValue":25.5,"costValueText":null,"isFree":false}`, 25.5, nil},
		"texto":    {`{"cost":"Pago","costValue":null,"costValueText":"Pagamento de DARM","isFree":false}`, nil, "Pagamento de DARM"},
		"gratuito": {`{"cost":"Gratuito","costValue":null,"costValueText":null,"isFree":true}`, nil, nil},
		"payload sem costValueText (Salesforce antigo)": {`{"cost":"Pago","costValue":10,"isFree":false}`, 10.0, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			info := sourceDataInfo(t, `{"slug":"s","name":"S","info":`+tc.info+`}`)
			if v, ok := info["costValue"]; !ok || v != tc.wantValue {
				t.Errorf("costValue=%v (presente=%v), want %v", v, ok, tc.wantValue)
			}
			if v, ok := info["costValueText"]; !ok || v != tc.wantValueText {
				t.Errorf("costValueText=%v (presente=%v), want %v", v, ok, tc.wantValueText)
			}
		})
	}
}

func TestBuildCartaTags_Cost(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := map[string]struct {
		cost   *string
		isFree bool
		want   []string
	}{
		"Gratuito":                {str("Gratuito"), true, []string{"Tributos", "IPTU", "Gratuito", "SMFP"}},
		"Pago numérico ou texto":  {str("Pago"), false, []string{"Tributos", "IPTU", "Pago", "SMFP"}},
		"cost null e isFree":      {nil, true, []string{"Tributos", "IPTU", "Gratuito", "SMFP"}},
		"cost null não gratuito":  {nil, false, []string{"Tributos", "IPTU", "SMFP"}},
		"cost vazio não gratuito": {str(""), false, []string{"Tributos", "IPTU", "SMFP"}},
		"cost vazio com isFree":   {str(""), true, []string{"Tributos", "IPTU", "Gratuito", "SMFP"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := sampleDetail("s", "S")
			d.Info.Cost = tc.cost
			d.Info.IsFree = tc.isFree
			if got := buildCartaTags(d); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("tags=%v want %v", got, tc.want)
			}
		})
	}
}
