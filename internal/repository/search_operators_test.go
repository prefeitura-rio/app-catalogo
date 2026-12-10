package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
	"github.com/prefeitura-rio/app-catalogo/internal/query"
)

// Sem exclusão nem frase, as listas semânticas seguem só com o filtro de
// elegibilidade; com elas, a restrição entra num parâmetro próprio, depois dos
// filtros (DEV-1170).
func TestSemanticListWhere(t *testing.T) {
	const where = "ci.status = 'active'"

	got, args, next, err := semanticListWhere(where, "emprego or vaga", 7)
	if err != nil || got != where || len(args) != 0 || next != 7 {
		t.Fatalf("sem restrição: where=%q args=%v next=%d err=%v", got, args, next, err)
	}

	got, args, next, err = semanticListWhere(where, `emprego -estagio`, 7)
	if err != nil {
		t.Fatalf("exclusão: %v", err)
	}
	if next != 8 || len(args) != 1 || args[0] != "-estagio" {
		t.Fatalf("exclusão: args=%v next=%d, esperado o argumento -estagio e o próximo índice 8", args, next)
	}
	if !strings.HasPrefix(got, where) || !strings.Contains(got, "ci.search_vector @@ (SELECT websearch_to_tsquery('portuguese', unaccent($7::text)))") {
		t.Fatalf("exclusão: restrição ausente no WHERE:\n%s", got)
	}

	for _, q := range []string{"emprego -", `"assistente social`, "emprego --estagio"} {
		if _, _, _, err := semanticListWhere(where, q, 7); !errors.Is(err, ErrSemanticSyntax) {
			t.Errorf("q=%q: err=%v, esperado ErrSemanticSyntax", q, err)
		}
	}
}

// A restrição vale nas listas semânticas, dentro do _knn e antes do LIMIT 50:
// o item excluído nunca ocupa uma das 50 vagas. A lista FTS já tem a query
// inteira e não ganha a restrição.
func TestHybridCTEs_RestrictOnlySemanticListsBeforeLimit(t *testing.T) {
	const where = "ci.status = 'active'"
	semWhere, _, _, err := semanticListWhere(where, "emprego -estagio", 5)
	if err != nil {
		t.Fatal(err)
	}
	restriction := strings.TrimPrefix(semWhere, where)

	for name, ctes := range map[string]string{
		"híbrida": hybridSearchCTEs(where, semWhere),
		"hyde":    hydeSearchCTEs(where, semWhere),
	} {
		fts := ctes[:strings.Index(ctes, "sem_knn AS (")]
		if strings.Contains(fts, restriction) {
			t.Errorf("%s: a lista FTS não deve ganhar a restrição:\n%s", name, fts)
		}
		for _, list := range []string{"sem", "hyde"} {
			start := strings.Index(ctes, list+"_knn AS (")
			if start < 0 {
				if list == "hyde" && name == "híbrida" {
					continue
				}
				t.Fatalf("%s: sem a CTE %s_knn", name, list)
			}
			knn := ctes[start:]
			knn = knn[:strings.Index(knn, "LIMIT 50")]
			if !strings.Contains(knn, restriction) {
				t.Errorf("%s: a restrição precisa estar no _knn de %s, antes do LIMIT 50:\n%s", name, list, knn)
			}
		}
	}
}

// operatorItem é um item da fixture; y é a segunda coordenada do embedding, e
// quanto maior, mais longe do vetor (1,0) das buscas.
type operatorItem struct {
	alias, title string
	y            float64
}

// operatorsFixture grava itens de um órgão próprio, todos com embedding, que
// vira o filtro da busca: assim as listas semânticas alcançam todos os itens
// (o piso de similaridade está desligado) e só a restrição de q os separa.
type operatorsFixture struct {
	pool  *pgxpool.Pool
	token string
	ids   map[string]string // apelido do item -> id
}

// testExactCatalogPool é o pool do banco de testes com enable_indexscan
// desligado: a busca semântica vira varredura exata, sem a aproximação do índice
// HNSW (que devolve poucos candidatos e deixaria o teste depender do que mais há
// no banco). Pula sem o banco, como testCatalogPool.
func testExactCatalogPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(testCatalogPool(t).Config().ConnString())
	if err != nil {
		t.Fatalf("config do pool: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["enable_indexscan"] = "off"
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("pool de varredura exata: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func newOperatorsFixture(t *testing.T, fixtureItems []operatorItem) *operatorsFixture {
	t.Helper()
	pool := testExactCatalogPool(t)
	ctx := context.Background()
	f := &operatorsFixture{pool: pool, token: fmt.Sprintf("orgop%d", time.Now().UnixNano()), ids: map[string]string{}}

	var items []*models.CatalogItem
	var exts []string
	for _, it := range fixtureItems {
		ext := f.token + "-" + it.alias
		exts = append(exts, ext)
		items = append(items, &models.CatalogItem{
			ExternalID:     ext,
			Source:         models.SourceSalesForce,
			Type:           models.TypeService,
			Title:          it.title,
			Organization:   f.token,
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
	if _, err := NewCatalogItemRepository(pool).UpsertBatch(ctx, items); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	for _, it := range fixtureItems {
		ext := f.token + "-" + it.alias
		if _, err := pool.Exec(ctx,
			`UPDATE catalog_items SET embedding = $1::vector WHERE external_id = $2`,
			testVectorLiteral(1, it.y), ext); err != nil {
			t.Fatalf("embedding %s: %v", it.alias, err)
		}
		var id string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM catalog_items WHERE external_id = $1`, ext).Scan(&id); err != nil {
			t.Fatalf("id %s: %v", it.alias, err)
		}
		f.ids[it.alias] = id
	}
	return f
}

func (f *operatorsFixture) request(q string, page, perPage int) *models.SearchRequest {
	return &models.SearchRequest{
		Q: q, Types: []models.ItemType{models.TypeService},
		Filters: models.SearchFilters{Orgao: f.token}, Page: page, PerPage: perPage,
	}
}

// aliases devolve os apelidos, em ordem alfabética, dos itens do resultado.
func (f *operatorsFixture) aliases(results []*SearchResult) []string {
	byID := make(map[string]string, len(f.ids))
	for alias, id := range f.ids {
		byID[id] = alias
	}
	got := make([]string, 0, len(results))
	for _, r := range results {
		got = append(got, byID[r.Item.ID.String()])
	}
	sort.Strings(got)
	return got
}

type hybridSearch func(ctx context.Context, req *models.SearchRequest) ([]*SearchResult, int, error)

// operatorSearchers são as duas buscas híbridas, com e sem HyDE, sobre o mesmo
// vetor de query (e, no HyDE, o mesmo vetor no documento hipotético).
func operatorSearchers(repo *SearchRepository) map[string]hybridSearch {
	vec := testVectorLiteral(1, 0)
	return map[string]hybridSearch{
		"híbrida": func(ctx context.Context, req *models.SearchRequest) ([]*SearchResult, int, error) {
			return repo.SearchHybrid(ctx, req, vec)
		},
		"hyde": func(ctx context.Context, req *models.SearchRequest) ([]*SearchResult, int, error) {
			return repo.SearchHybridWithHyDE(ctx, req, vec, vec)
		},
	}
}

// assertSearch confere que a busca de q traz exatamente os itens want (por
// apelido) e que o total é o tamanho dessa lista.
func assertSearch(t *testing.T, f *operatorsFixture, search hybridSearch, q string, want ...string) {
	t.Helper()
	results, total, err := search(context.Background(), f.request(q, 1, 100))
	if err != nil {
		t.Fatalf("q=%q: %v", q, err)
	}
	got := f.aliases(results)
	if strings.Join(got, ",") != strings.Join(want, ",") || total != len(want) {
		t.Errorf("q=%q: itens %v e total %d; esperado itens %v e total %d", q, got, total, want, len(want))
	}
}

// DEV-1170: `emprego -estagio` não traz os itens que casam "estagio" pelo
// search_vector, venham do FTS ou de qualquer lista semântica, nem no total;
// sem a exclusão, as listas semânticas seguem trazendo todos os itens.
func TestSearchHybrid_ExclusionAppliesToSemanticLists(t *testing.T) {
	f := newOperatorsFixture(t, []operatorItem{
		{"a-emprego", "Vaga de emprego", 0.1},
		{"b-misto", "Emprego e estágio na prefeitura", 0.2},
		{"c-estagio-riotur", "Informações sobre inscrição para estágio na Riotur", 0.3},
		{"d-estagio-multirio", "Informações sobre trabalho ou estágio na MultiRio", 0.4},
		{"e-atendimento", "Atendimento geral ao cidadão", 0.5},
		{"f-curso", "Curso de capacitação", 0.6},
	})

	for name, search := range operatorSearchers(NewSearchRepository(f.pool)) {
		t.Run(name, func(t *testing.T) {
			// Controle: sem a exclusão, as listas semânticas trazem os serviços de estágio.
			assertSearch(t, f, search, "emprego",
				"a-emprego", "b-misto", "c-estagio-riotur", "d-estagio-multirio", "e-atendimento", "f-curso")

			assertSearch(t, f, search, "emprego -estagio", "a-emprego", "e-atendimento", "f-curso")
			assertSearch(t, f, search, "-estagio emprego", "a-emprego", "e-atendimento", "f-curso")
			assertSearch(t, f, search, "emprego -Estágio", "a-emprego", "e-atendimento", "f-curso")
			assertSearch(t, f, search, "emprego -estagio -curso", "a-emprego", "e-atendimento")
			// Os dois ramos do or excluem coisas diferentes: cada item só precisa
			// escapar de um deles, como no FTS.
			assertSearch(t, f, search, "emprego -estagio or -curso",
				"a-emprego", "b-misto", "c-estagio-riotur", "d-estagio-multirio", "e-atendimento", "f-curso")
		})
	}
}

// Com frase entre aspas o resultado traz só itens que casam a frase, pelo mesmo
// search_vector do FTS: as palavras soltas, fora de ordem ou separadas, não
// bastam. Frase excluída tira os itens que a casam.
func TestSearchHybrid_PhraseAppliesToSemanticLists(t *testing.T) {
	f := newOperatorsFixture(t, []operatorItem{
		{"a-social", "Atendimento de assistente social", 0.1},
		{"b-plantao", "Plantão do assistente social no CRAS", 0.2},
		{"c-separado", "Assistente de escritório e atendimento social", 0.3},
		{"d-ordem", "Social assistente de atendimento", 0.4},
		{"e-curso", "Curso de padaria", 0.5},
	})

	for name, search := range operatorSearchers(NewSearchRepository(f.pool)) {
		t.Run(name, func(t *testing.T) {
			// Controle: sem aspas, as listas semânticas trazem todos.
			assertSearch(t, f, search, "assistente social",
				"a-social", "b-plantao", "c-separado", "d-ordem", "e-curso")

			assertSearch(t, f, search, `"assistente social"`, "a-social", "b-plantao")
			// O termo solto não restringe as listas semânticas: o item com a frase
			// entra mesmo sem o termo, e o FTS (que exige os dois) não traz nenhum.
			assertSearch(t, f, search, `padaria "assistente social"`, "a-social", "b-plantao")
			assertSearch(t, f, search, `"assistente social" or "curso de padaria"`, "a-social", "b-plantao", "e-curso")
			assertSearch(t, f, search, `atendimento -"assistente social"`, "c-separado", "d-ordem", "e-curso")
			assertSearch(t, f, search, `"assistente social" -plantao`, "a-social")
		})
	}
}

// A restrição está na mesma consulta do LIMIT 50 das listas semânticas: 60 itens
// excluídos mais próximos do vetor que os permitidos não consomem as 50 vagas,
// então a recuperação semântica do resto da consulta se mantém.
func TestSearchHybrid_ExclusionDoesNotConsumeSemanticSlots(t *testing.T) {
	var items []operatorItem
	for i := 0; i < 60; i++ {
		items = append(items, operatorItem{fmt.Sprintf("estagio-%02d", i), fmt.Sprintf("Estágio número %d", i), 0.001 * float64(i+1)})
	}
	for i := 0; i < 3; i++ {
		items = append(items, operatorItem{fmt.Sprintf("permitido-%d", i), fmt.Sprintf("Atendimento geral %d", i), 1 + float64(i)})
	}
	f := newOperatorsFixture(t, items)

	for name, search := range operatorSearchers(NewSearchRepository(f.pool)) {
		t.Run(name, func(t *testing.T) {
			results, total, err := search(context.Background(), f.request("emprego", 1, 100))
			if err != nil || total != 50 || len(results) != 50 {
				t.Fatalf("controle: %d itens, total %d, err %v; esperado as 50 vagas ocupadas pelos itens de estágio", len(results), total, err)
			}
			assertSearch(t, f, search, "emprego -estagio", "permitido-0", "permitido-1", "permitido-2")
		})
	}
}

// Operando que o dicionário esvazia (só stopwords) some do tsquery, no FTS e na
// restrição: `-de` não restringe as listas semânticas.
func TestSearchHybrid_StopwordRestrictionDoesNotRestrict(t *testing.T) {
	f := newOperatorsFixture(t, []operatorItem{
		{"a-emprego", "Vaga de emprego", 0.1},
		{"b-curso", "Curso de capacitação", 0.2},
	})
	for name, search := range operatorSearchers(NewSearchRepository(f.pool)) {
		t.Run(name, func(t *testing.T) {
			assertSearch(t, f, search, "emprego -de", "a-emprego", "b-curso")
			assertSearch(t, f, search, `emprego -"de a"`, "a-emprego", "b-curso")
		})
	}
}

// A paginação com restrição cobre a lista inteira, sem repetir itens, e a página
// além do fim devolve o total pela contagem da lista, que repete a restrição.
func TestSearchHybrid_ExclusionPaginatesAndCountsBeyondEnd(t *testing.T) {
	f := newOperatorsFixture(t, []operatorItem{
		{"a", "Vaga de emprego", 0.1},
		{"b", "Estágio na prefeitura", 0.2},
		{"c", "Atendimento geral", 0.3},
		{"d", "Curso de capacitação", 0.4},
		{"e", "Estágio de verão", 0.5},
	})
	for name, search := range operatorSearchers(NewSearchRepository(f.pool)) {
		t.Run(name, func(t *testing.T) {
			seen := map[string]int{}
			for page := 1; page <= 2; page++ {
				results, total, err := search(context.Background(), f.request("emprego -estagio", page, 2))
				if err != nil || total != 3 {
					t.Fatalf("página %d: total %d, err %v; esperado total 3", page, total, err)
				}
				for _, alias := range f.aliases(results) {
					seen[alias]++
				}
			}
			if len(seen) != 3 || seen["a"] != 1 || seen["c"] != 1 || seen["d"] != 1 {
				t.Fatalf("união das páginas = %v; esperado a, c e d uma vez cada", seen)
			}
			results, total, err := search(context.Background(), f.request("emprego -estagio", 3, 2))
			if err != nil || len(results) != 0 || total != 3 {
				t.Fatalf("além do fim: %d itens, total %d, err %v; esperado 0 itens e total 3", len(results), total, err)
			}
		})
	}
}

// Sintaxe que o Go não lê com a certeza de que o Postgres a leria igual não vai
// para as listas semânticas: o serviço usa a busca só FTS.
func TestSearchHybrid_UnsupportedSyntaxIsError(t *testing.T) {
	f := newOperatorsFixture(t, []operatorItem{{"a", "Vaga de emprego", 0.1}})
	for name, search := range operatorSearchers(NewSearchRepository(f.pool)) {
		t.Run(name, func(t *testing.T) {
			for _, q := range []string{"emprego -", `emprego "vaga`, "emprego --estagio", "a|-b"} {
				if _, _, err := search(context.Background(), f.request(q, 1, 10)); !errors.Is(err, ErrSemanticSyntax) {
					t.Errorf("q=%q: err=%v, esperado ErrSemanticSyntax", q, err)
				}
			}
		})
	}
}

// A restrição que o Go monta é a query inteira com os termos soltos satisfeitos:
// para cada documento, restrição(documento) == query(documento + termos soltos),
// pelo websearch_to_tsquery do Postgres. Garante que o Go e o Postgres repartem
// a query igual, inclusive o `or`, que separa grupos de termos ligados por E.
func TestParseScope_RestrictionMatchesFullQueryWithLooseTermsSatisfied(t *testing.T) {
	pool := testCatalogPool(t)
	ctx := context.Background()

	const looseWords = "emprego vaga curso"
	queries := []string{
		"emprego -estagio",
		"-estagio emprego vaga",
		"emprego -estagio -jovem",
		`"assistente social"`,
		`emprego "assistente social"`,
		`"assistente social" -estagio`,
		`emprego -"assistente social"`,
		`"assistente social" or "serviço social"`,
		`"assistente social" or vaga`,
		"-estagio or -jovem",
		"emprego -estagio or vaga",
		`emprego -estagio or "serviço social" -jovem`,
		`curso "serviço social" or -estagio vaga`,
		"emprego, vaga? -estagio.",
	}
	documents := []string{
		"", "emprego", "estagio", "emprego estagio", "vaga jovem", "emprego vaga curso estagio jovem",
		"assistente social", "social assistente", "assistente de atendimento social",
		"servico social jovem", "emprego assistente social estagio", "curso servico social",
		"estagio assistente social", "jovem social assistente", "vaga serviço social estagio",
	}
	for _, q := range queries {
		scope := query.ParseScope(q)
		if !scope.Supported {
			t.Fatalf("q=%q fora do subconjunto lido pelo parser", q)
		}
		for _, doc := range documents {
			var full, restricted bool
			err := pool.QueryRow(ctx, `
				SELECT (to_tsvector('portuguese', unaccent($3)) || to_tsvector('portuguese', $4))
				         @@ websearch_to_tsquery('portuguese', unaccent($1)),
				       $2 = '' OR numnode(websearch_to_tsquery('portuguese', unaccent($2))) = 0
				         OR to_tsvector('portuguese', unaccent($3)) @@ websearch_to_tsquery('portuguese', unaccent($2))`,
				q, scope.Restriction, doc, looseWords).Scan(&full, &restricted)
			if err != nil {
				t.Fatalf("q=%q: %v", q, err)
			}
			if full != restricted {
				t.Errorf("q=%q (restrição %q), documento %q: query com termos soltos = %v, restrição = %v",
					q, scope.Restriction, doc, full, restricted)
			}
		}
	}
}
