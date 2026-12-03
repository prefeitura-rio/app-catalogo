package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

// PropagateHierarchyLabels remonta as tags a partir de source_data->info. Com o
// custo em texto livre (costValue null, costValueText preenchido) a tag de custo
// continua sendo o cost, e source_data->info mantém costValueText intacto.
func TestPropagateHierarchyLabels_CostTagFromSourceData(t *testing.T) {
	pool := testCatalogPool(t)
	carta := NewCartaRepository(pool)
	items := NewCatalogItemRepository(pool)
	ctx := context.Background()
	sfx := time.Now().UnixNano()

	cases := map[string]struct {
		info string
		want []string
	}{
		"pago em texto livre": {`{"cost":"Pago","costValue":null,"costValueText":"Pagamento de DARM","isFree":false}`,
			[]string{"Tema Novo", "Sub Novo", "Pago", "ORG"}},
		"pago numérico": {`{"cost":"Pago","costValue":25.5,"costValueText":null,"isFree":false}`,
			[]string{"Tema Novo", "Sub Novo", "Pago", "ORG"}},
		"gratuito": {`{"cost":"Gratuito","costValue":null,"costValueText":null,"isFree":true}`,
			[]string{"Tema Novo", "Sub Novo", "Gratuito", "ORG"}},
		"cost null e não gratuito": {`{"cost":null,"costValue":null,"costValueText":null,"isFree":false}`,
			[]string{"Tema Novo", "Sub Novo", "ORG"}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			extID := fmt.Sprintf("test-cost-tags-%d-%s", sfx, strings.ReplaceAll(name, " ", "-"))
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM catalog_items WHERE external_id = $1`, extID)
			})

			sourceData := json.RawMessage(fmt.Sprintf(
				`{"slug":%q,"themeName":"Tema Velho","subthemeName":"Sub Velho","responsibleOrgUnitShortName":"ORG","info":%s}`,
				extID, tc.info))
			if err := items.Upsert(ctx, &models.CatalogItem{
				ExternalID: extID, Source: models.SourceSalesForce, Type: models.TypeService,
				Title: "Serviço custo", Status: models.StatusActive,
				Tags:       []string{"Tema Velho", "Sub Velho", "ORG"},
				SourceData: sourceData, ThemeSlug: "tema-cost-test", SubthemeSlug: "sub-cost-test",
			}); err != nil {
				t.Fatalf("upsert: %v", err)
			}

			n, err := carta.PropagateHierarchyLabels(ctx, []models.CartaHierarchyLabel{{
				ThemeSlug: "tema-cost-test", ThemeName: "Tema Novo",
				SubthemeSlug: "sub-cost-test", SubthemeName: "Sub Novo",
				ServiceSlugs: []string{extID},
			}})
			if err != nil || n != 1 {
				t.Fatalf("propagate: n=%d err=%v", n, err)
			}

			var tags []string
			var info []byte
			if err := pool.QueryRow(ctx,
				`SELECT tags, source_data->'info' FROM catalog_items WHERE external_id = $1`, extID,
			).Scan(&tags, &info); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(tags, tc.want) {
				t.Errorf("tags=%v want %v", tags, tc.want)
			}
			var got, want map[string]any
			_ = json.Unmarshal(info, &got)
			_ = json.Unmarshal([]byte(tc.info), &want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("source_data->info alterado pela propagação: %v want %v", got, want)
			}

			// Round-trip do detalhe publicado: o repositório devolve o que foi gravado.
			detail, redirect, err := carta.GetServiceDetail(ctx, extID)
			if err != nil || redirect != "" || len(detail) == 0 {
				t.Fatalf("GetServiceDetail: err=%v redirect=%q len=%d", err, redirect, len(detail))
			}
			var payload struct{ Info map[string]any }
			if err := json.Unmarshal(detail, &payload); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(payload.Info, want) {
				t.Errorf("GetServiceDetail info=%v want %v", payload.Info, want)
			}
		})
	}
}
