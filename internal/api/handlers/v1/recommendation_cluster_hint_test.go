package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/prefeitura-rio/app-catalogo/internal/cache"
	"github.com/prefeitura-rio/app-catalogo/internal/models"
	"github.com/prefeitura-rio/app-catalogo/internal/repository"
	"github.com/prefeitura-rio/app-catalogo/internal/services"
)

func TestRecommendationsAnonymous_ClusterHint(t *testing.T) {
	pool := testRecommendationPool(t)
	repo := repository.NewCatalogItemRepository(pool)
	ctx := context.Background()
	prefix := fmt.Sprintf("cluster-hint-%d-", time.Now().UnixNano())
	fixtures := []*models.CatalogItem{
		{ExternalID: prefix + "course", Title: prefix + "course", Source: models.SourceCourses, Type: models.TypeCourse,
			Status: models.StatusActive, Modalidade: "presencial", Bairros: []string{"Campo Grande"},
			TargetAudience: json.RawMessage(`{"faixa_etaria":["55-64","60+"],"renda":"ate_1sm"}`)},
		{ExternalID: prefix + "job", Title: prefix + "job", Source: models.SourceJobs, Type: models.TypeJob,
			Status: models.StatusActive, Modalidade: "presencial", Bairros: []string{"Tijuca"},
			TargetAudience: json.RawMessage(`{"faixa_etaria":["25-34"],"renda":"ate_1sm"}`)},
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, `DELETE FROM catalog_items WHERE external_id IN ($1, $2)`, fixtures[0].ExternalID, fixtures[1].ExternalID); err != nil {
			t.Errorf("remover itens sintéticos: %v", err)
		}
	})
	if _, err := repo.UpsertBatch(ctx, fixtures); err != nil {
		t.Fatalf("gravar itens sintéticos: %v", err)
	}

	// Sem Redis para que cada consulta exercite o ranking real, não um cache de outro teste.
	redis := cache.NewRedisCache("127.0.0.1", 1, "", 0, 1, 0)
	handler := NewRecommendationHandler(services.NewRecommendationService(repo, redis, models.DefaultWeights, time.Minute, time.Minute), nil)
	engine := gin.New()
	const path = "/api/public/recommendations"
	engine.GET(path, handler.Anonymous)

	getFixtures := func(t *testing.T, hint string) []*models.RankedItem {
		t.Helper()
		query := path + "?context=after_search&limit=50&types=course&types=job"
		if hint != "" {
			query += "&cluster_hint=" + url.QueryEscape(hint)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, query, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, esperado 200: %s", w.Code, w.Body.String())
		}
		var resp models.RecommendationResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("resposta inválida: %v", err)
		}
		if resp.Personalized || resp.Context != models.ContextAfterSearch {
			t.Fatalf("personalized=%v context=%q; esperava recomendação anônima after_search", resp.Personalized, resp.Context)
		}
		var items []*models.RankedItem
		for _, item := range resp.Items {
			if item.Title == fixtures[0].Title || item.Title == fixtures[1].Title {
				items = append(items, item)
			}
		}
		if len(items) != len(fixtures) {
			t.Fatalf("encontrou %d de %d itens sintéticos", len(items), len(fixtures))
		}
		return items
	}

	neutral := getFixtures(t, "")
	if neutral[0].Score != neutral[1].Score || !maps.Equal(neutral[0].ScoreBreakdown, neutral[1].ScoreBreakdown) {
		t.Fatal("sem hint, bairro e faixa etária diferentes não devem mudar a pontuação neutra")
	}
	if breakdown := neutral[0].ScoreBreakdown; breakdown["localizacao"] != 0.13 || breakdown["faixa_etaria"] != 0.08 {
		t.Fatalf("pontuação neutra de localização/faixa etária mudou: %v", breakdown)
	}
	for _, tc := range []struct {
		name, hint, dimension string
		preferred             *models.CatalogItem
		contribution          float64
	}{
		{name: "bairro", hint: "  campo GRANDE ", dimension: "localizacao", preferred: fixtures[0], contribution: 0.20},
		{name: "faixa etária", hint: "25-34", dimension: "faixa_etaria", preferred: fixtures[1], contribution: 0.10},
		{name: "segunda faixa etária", hint: "55-64", dimension: "faixa_etaria", preferred: fixtures[0], contribution: 0.10},
		{name: "faixa etária aberta", hint: "60+", dimension: "faixa_etaria", preferred: fixtures[0], contribution: 0.10},
		{name: "hint sem correspondência", hint: "Bairro inexistente"},
		{name: "faixa etária sem correspondência", hint: "35-44"},
		{name: "hint em branco", hint: "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := getFixtures(t, tc.hint)
			if tc.preferred != nil && items[0].Title != tc.preferred.Title {
				t.Errorf("o item correspondente ao hint deveria aparecer primeiro entre os itens sintéticos")
			}
			for _, item := range items {
				want := maps.Clone(neutral[0].ScoreBreakdown)
				matched := tc.preferred != nil && item.Title == tc.preferred.Title
				if matched {
					want[tc.dimension] = tc.contribution
					if item.Score <= neutral[0].Score {
						t.Errorf("score do item correspondente = %.2f; deveria superar %.2f", item.Score, neutral[0].Score)
					}
				} else if item.Score != neutral[0].Score {
					t.Errorf("score sem correspondência = %.2f; esperado %.2f", item.Score, neutral[0].Score)
				}
				if !maps.Equal(item.ScoreBreakdown, want) {
					t.Errorf("item %s: score_breakdown=%v; esperado %v", item.Type, item.ScoreBreakdown, want)
				}
			}
		})
	}
}
