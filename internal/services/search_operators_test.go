package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prefeitura-rio/app-catalogo/internal/clients"
	"github.com/prefeitura-rio/app-catalogo/internal/models"
	"github.com/prefeitura-rio/app-catalogo/internal/repository"
)

// recordingEncoder guarda os textos que a busca manda ao embedding e ao HyDE.
// Todos os vetores apontam para 0°, perto dos itens da fixture.
type recordingEncoder struct {
	mu       sync.Mutex
	embedded []string
	hyde     []string
	hydeErr  error
}

func (e *recordingEncoder) EmbedQuery(_ context.Context, text string) ([]float32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.embedded = append(e.embedded, text)
	return angleVector(0), nil
}

func (e *recordingEncoder) GenerateHyDE(_ context.Context, q string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hyde = append(e.hyde, q)
	if e.hydeErr != nil {
		return "", e.hydeErr
	}
	return "documento sobre " + q, nil
}

func (e *recordingEncoder) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.embedded) + len(e.hyde)
}

// DEV-1170: as exclusões e as frases de q valem nas listas semânticas, o
// embedding e o HyDE saem do texto sem os termos excluídos, e q que o Go não lê
// com certeza, ou que só exclui, cai para a busca só FTS.
func TestSearchService_QueryOperatorsApplyToSemanticLists(t *testing.T) {
	pool := integrationPool(t)
	redis := integrationRedis(t)
	ctx := context.Background()

	token := fmt.Sprintf("orgoperadores%d", time.Now().UnixNano())
	titles := map[string]string{
		"emprego":   "Vaga de emprego",
		"estagio":   "Informações sobre inscrição para estágio na Riotur",
		"social":    "Atendimento de assistente social",
		"separado":  "Assistente administrativo e atendimento social",
		"atendimen": "Atendimento geral ao cidadão",
	}
	var items []*models.CatalogItem
	var exts []string
	for alias, title := range titles {
		ext := token + "-" + alias
		exts = append(exts, ext)
		items = append(items, &models.CatalogItem{
			ExternalID:     ext,
			Source:         models.SourceSalesForce,
			Type:           models.TypeService,
			Title:          title,
			Organization:   token,
			Status:         models.StatusActive,
			Tags:           []string{},
			Bairros:        []string{},
			TargetAudience: json.RawMessage(`{}`),
			SourceData:     json.RawMessage(`{}`),
		})
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM catalog_items WHERE external_id = ANY($1::text[])`, exts)
	})
	if _, err := repository.NewCatalogItemRepository(pool).UpsertBatch(ctx, items); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	for i, ext := range exts {
		if _, err := pool.Exec(ctx,
			`UPDATE catalog_items SET embedding = $1::vector WHERE external_id = $2`,
			clients.VectorLiteral(angleVector(float64(i)*3)), ext); err != nil {
			t.Fatalf("embedding %s: %v", ext, err)
		}
	}

	var cacheKeys []string
	t.Cleanup(func() {
		if len(cacheKeys) > 0 {
			_ = redis.Del(context.Background(), cacheKeys...)
		}
	})
	searchRepo := repository.NewSearchRepository(pool)
	search := func(t *testing.T, enc *recordingEncoder, q string) []string {
		t.Helper()
		svc := NewSearchService(searchRepo, redis, time.Minute, time.Minute, nil, nil)
		svc.encoder = enc
		svc.vectorStore = newMemoryStore()
		req := &models.SearchRequest{
			Q: q, Types: []models.ItemType{models.TypeService},
			Filters: models.SearchFilters{Orgao: token}, Page: 1, PerPage: 100,
		}
		cacheKey := svc.cacheKey(req)
		cacheKeys = append(cacheKeys, cacheKey)
		_ = redis.Del(ctx, cacheKey) // a mesma busca de outra variante não vem do cache de resultados
		resp, err := svc.Search(ctx, req)
		if err != nil {
			t.Fatalf("q=%q: %v", q, err)
		}
		got := make([]string, 0, len(resp.Items))
		for _, item := range resp.Items {
			got = append(got, item.Title)
		}
		sort.Strings(got)
		if resp.Total != len(resp.Items) {
			t.Errorf("q=%q: total %d, %d itens na página única", q, resp.Total, len(resp.Items))
		}
		return got
	}
	titlesOf := func(aliases ...string) []string {
		got := make([]string, 0, len(aliases))
		for _, alias := range aliases {
			got = append(got, titles[alias])
		}
		sort.Strings(got)
		return got
	}

	for name, hydeErr := range map[string]error{
		"com HyDE": nil,
		"sem HyDE": errors.New("hyde indisponível"),
	} {
		t.Run(name, func(t *testing.T) {
			newEnc := func() *recordingEncoder { return &recordingEncoder{hydeErr: hydeErr} }
			assertTexts := func(t *testing.T, enc *recordingEncoder, want string) {
				t.Helper()
				if len(enc.hyde) != 1 || enc.hyde[0] != want {
					t.Errorf("HyDE gerado de %q; esperado só de %q", enc.hyde, want)
				}
				if !slices.Contains(enc.embedded, want) {
					t.Errorf("embedding gerado de %q; esperado o texto %q", enc.embedded, want)
				}
				for _, text := range enc.embedded {
					if strings.Contains(text, "estagio") || strings.Contains(text, `"`) {
						t.Errorf("embedding gerado com operador ou termo excluído: %q", text)
					}
				}
			}

			// Controle: sem a exclusão, as listas semânticas trazem o serviço de estágio.
			enc := newEnc()
			if got, want := search(t, enc, "emprego"), titlesOf("emprego", "estagio", "social", "separado", "atendimen"); strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("q=emprego: %q; esperado %q", got, want)
			}
			assertTexts(t, enc, "emprego")

			enc = newEnc()
			if got, want := search(t, enc, "emprego -estagio"), titlesOf("emprego", "social", "separado", "atendimen"); strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("q=emprego -estagio: %q; esperado %q", got, want)
			}
			assertTexts(t, enc, "emprego")

			enc = newEnc()
			if got, want := search(t, enc, `"assistente social"`), titlesOf("social"); strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf(`q="assistente social": %q; esperado %q`, got, want)
			}
			assertTexts(t, enc, "assistente social")
		})
	}

	t.Run("só exclusão ou sintaxe ilegível: busca só FTS", func(t *testing.T) {
		enc := &recordingEncoder{}
		// FTS de `-estagio`: todo item que não casa "estagio".
		if got, want := search(t, enc, "-estagio"), titlesOf("emprego", "social", "separado", "atendimen"); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("q=-estagio: %q; esperado %q", got, want)
		}
		// O hífen final cai fora do FTS: só os itens com "emprego".
		if got, want := search(t, enc, "emprego -"), titlesOf("emprego"); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("q=emprego -: %q; esperado %q", got, want)
		}
		if got, want := search(t, enc, `emprego "vaga`), titlesOf("emprego"); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf(`q=emprego "vaga: %q; esperado %q`, got, want)
		}
		if enc.calls() != 0 {
			t.Errorf("embedding/HyDE chamados %d vezes; a busca só FTS não os usa", enc.calls())
		}
	})
}
