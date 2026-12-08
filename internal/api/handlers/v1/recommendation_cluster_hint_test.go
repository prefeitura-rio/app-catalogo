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
	"github.com/jackc/pgx/v5/pgxpool"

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

	engine := recommendationsWithoutRedis(repo)
	getFixtures := func(t *testing.T, hint string) []*models.RankedItem {
		t.Helper()
		query := "?context=after_search&limit=50&types=course&types=job"
		if hint != "" {
			query += "&cluster_hint=" + url.QueryEscape(hint)
		}
		resp := requestPublicRecommendations(t, engine, query)
		if resp.Context != models.ContextAfterSearch {
			t.Fatalf("context=%q; esperado after_search", resp.Context)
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

func TestRecommendationsAnonymous_ClusterHintPreservesJourneyBoost(t *testing.T) {
	pool := testRecommendationPool(t)
	repo := repository.NewCatalogItemRepository(pool)
	ctx := context.Background()
	prefix := fmt.Sprintf("cluster-journey-%d-", time.Now().UnixNano())
	fixtures := make([]*models.CatalogItem, 0, 6)
	for n := range 4 {
		id := fmt.Sprintf("%sservice-%d", prefix, n)
		fixtures = append(fixtures, &models.CatalogItem{
			ExternalID: id, Title: id, Source: models.SourceSalesForce, Type: models.TypeService, Status: models.StatusActive,
		})
	}
	from := &models.CatalogItem{
		ExternalID: prefix + "course", Title: prefix + "course", Source: models.SourceCourses, Type: models.TypeCourse, Status: models.StatusActive,
	}
	job := &models.CatalogItem{
		ExternalID: prefix + "job", Title: prefix + "job", Source: models.SourceJobs, Type: models.TypeJob, Status: models.StatusActive,
		Bairros: []string{"Tijuca"}, Modalidade: "presencial",
	}
	fixtures = append(fixtures, from, job)
	target := fixtures[0]
	t.Cleanup(func() {
		execJourneyFixtureSQL(t, pool, `DELETE FROM catalog_item_journeys WHERE from_external_id = $1 AND from_source = $2`, from.ExternalID, from.Source)
		execJourneyFixtureSQL(t, pool, `DELETE FROM catalog_items WHERE starts_with(external_id, $1)`, prefix)
	})
	if _, err := repo.UpsertBatch(ctx, fixtures); err != nil {
		t.Fatalf("gravar itens sintéticos: %v", err)
	}
	// Com limit=2, os seis candidatos mais recentes precisam ser os itens deste teste.
	execJourneyFixtureSQL(t, pool, `UPDATE catalog_items SET created_at = '2100-01-01T00:00:00Z' WHERE starts_with(external_id, $1)`, prefix)
	execJourneyFixtureSQL(t, pool, `INSERT INTO catalog_item_journeys (from_external_id, from_source, to_external_id, to_source, weight)
		VALUES ($1, $2, $3, $4, 0.5)`, from.ExternalID, from.Source, target.ExternalID, target.Source)

	engine := recommendationsWithoutRedis(repo)
	const query = "?context=homepage&limit=2&types=service&types=course&types=job"
	neutral := requestPublicRecommendations(t, engine, query)
	if len(neutral.Items) != 2 || neutral.Items[0].Title != target.Title || neutral.Items[0].ScoreBreakdown["journey"] != 0.10 {
		t.Fatal("o serviço sintético deveria liderar o controle com o bônus da jornada")
	}

	hinted := requestPublicRecommendations(t, engine, query+"&cluster_hint=Tijuca")
	if len(hinted.Items) != 2 {
		t.Fatalf("recebeu %d itens, esperava 2", len(hinted.Items))
	}
	if got, want := hinted.Items[0], neutral.Items[0]; got.ID != want.ID || got.Score != want.Score || !maps.Equal(got.ScoreBreakdown, want.ScoreBreakdown) {
		t.Errorf("o serviço sem correspondência perdeu sua posição ou pontuação de jornada: controle=%v (%v), com hint=%v (%v)",
			want.Type, want.ScoreBreakdown, got.Type, got.ScoreBreakdown)
	}
	if hinted.Items[1].Title != job.Title || hinted.Items[1].ScoreBreakdown["localizacao"] != 0.20 {
		t.Error("a vaga que corresponde ao bairro deveria aparecer após o serviço, com bônus de localização")
	}
}

func execJourneyFixtureSQL(t *testing.T, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("preparar/limpar fixtures de jornada: %v", err)
	}
}

func recommendationsWithoutRedis(repo *repository.CatalogItemRepository) *gin.Engine {
	// Sem Redis para que cada consulta exercite o ranking real, não um cache de outro teste.
	redis := cache.NewRedisCache("127.0.0.1", 1, "", 0, 1, 0)
	handler := NewRecommendationHandler(services.NewRecommendationService(repo, redis, models.DefaultWeights, time.Minute, time.Minute), nil)
	engine := gin.New()
	engine.GET("/api/public/recommendations", handler.Anonymous)
	return engine
}

func requestPublicRecommendations(t *testing.T, engine http.Handler, query string) models.RecommendationResponse {
	t.Helper()
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/public/recommendations"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, esperado 200: %s", w.Code, w.Body.String())
	}
	var resp models.RecommendationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("resposta inválida: %v", err)
	}
	if resp.Personalized {
		t.Fatal("personalized deve ser false na rota pública")
	}
	return resp
}
