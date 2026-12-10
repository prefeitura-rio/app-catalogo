package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

func boolPtr(b bool) *bool { return &b }

// DEV-575: os filtros de curso e de vaga entram no WHERE de toda busca (FTS,
// híbrida e HyDE usam buildFilterClauses), cada um restrito ao tipo dele.
func TestBuildFilterClauses_FiltrosDeCursoEVaga(t *testing.T) {
	cases := []struct {
		name     string
		filters  models.SearchFilters
		contains []string
		args     []interface{}
	}{
		{"turno", models.SearchFilters{Turno: "noturno"},
			[]string{"(ci.type <> 'course' OR (upper(ci.source_data->>'turno') = $1))"},
			[]interface{}{"NOITE"}},
		{"regime", models.SearchFilters{RegimeContratacao: " temporario "},
			[]string{"ci.type <> 'job' OR", "ci.source_data->'regime_contratacao'->>'descricao'", "lower(unaccent($1))"},
			[]interface{}{"temporario"}},
		{"modelo", models.SearchFilters{ModeloTrabalho: "hibrido"},
			[]string{"ci.type <> 'job' OR", "ci.source_data->'modelo_trabalho'->>'descricao'", "lower(unaccent($1))"},
			[]interface{}{"hibrido"}},
		{"pcd true", models.SearchFilters{PCD: boolPtr(true)},
			[]string{"(ci.type <> 'job' OR (ci.source_data->>'acessibilidade_pcd' = 'exclusivo_pcd'))"}, nil},
		{"pcd false", models.SearchFilters{PCD: boolPtr(false)},
			[]string{"(ci.type <> 'job' OR (ci.source_data->>'acessibilidade_pcd' IS DISTINCT FROM 'exclusivo_pcd'))"}, nil},
		{"faixa com teto", models.SearchFilters{FaixaSalarial: models.FaixaSalarial2a4SM},
			[]string{"ci.type <> 'job' OR", "> $1::float8", "<= $2::float8"},
			[]interface{}{2 * models.SalarioMinimo, 4 * models.SalarioMinimo}},
		{"faixa sem teto", models.SearchFilters{FaixaSalarial: models.FaixaSalarialAcima4SM},
			[]string{"ci.type <> 'job' OR", "> $1::float8"},
			[]interface{}{4 * models.SalarioMinimo}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: tc.filters}, 1)
			for _, want := range tc.contains {
				if !strings.Contains(sql, want) {
					t.Errorf("cláusula sem %q:\n%s", want, sql)
				}
			}
			if fmt.Sprint(args) != fmt.Sprint(tc.args) {
				t.Errorf("args = %v, want %v", args, tc.args)
			}
			if next != 1+len(tc.args) {
				t.Errorf("next = %d, want %d", next, 1+len(tc.args))
			}
		})
	}

	// Vazio e faixa desconhecida não acrescentam cláusula.
	sql, args, _ := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Turno: "  ", FaixaSalarial: "xyz"}}, 1)
	if strings.Contains(sql, "ci.type <>") || len(args) != 0 {
		t.Errorf("filtro vazio virou cláusula: %q %v", sql, args)
	}
	if strings.Contains(sql, "faixa") {
		t.Errorf("sql inesperado: %q", sql)
	}
}

// DEV-1095: gratuito compara com o gratuito que o app-go-api informa de cada
// curso (source_data) e só restringe cursos. Sem o parâmetro não há cláusula.
func TestBuildFilterClauses_Gratuito(t *testing.T) {
	for _, tc := range []struct {
		gratuito bool
		want     string
	}{
		{true, "(ci.type <> 'course' OR (ci.source_data->>'gratuito' = 'true'))"},
		{false, "(ci.type <> 'course' OR (ci.source_data->>'gratuito' = 'false'))"},
	} {
		sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Gratuito: boolPtr(tc.gratuito)}}, 4)
		if !strings.Contains(sql, tc.want) {
			t.Errorf("gratuito=%v: cláusula sem %q:\n%s", tc.gratuito, tc.want, sql)
		}
		if len(args) != 0 || next != 4 {
			t.Errorf("gratuito=%v não leva argumento: args=%v next=%d, want [] 4", tc.gratuito, args, next)
		}
	}

	base, baseArgs, baseNext := buildFilterClauses(&models.SearchRequest{}, 1)
	sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Gratuito: nil}}, 1)
	if sql != base || len(args) != len(baseArgs) || next != baseNext {
		t.Errorf("sem gratuito o WHERE mudou: %q %v", sql, args)
	}
}

// DEV-1095: o SQL do gratuito roda de verdade contra o Postgres em todas as
// buscas: true devolve só os cursos que a fonte informa como gratuitos, false só
// os pagos, curso sem a informação fica fora dos dois, e os outros tipos nunca
// são restringidos.
func TestSearch_FiltroGratuito(t *testing.T) {
	pool := testCatalogPool(t)
	itemRepo := NewCatalogItemRepository(pool)
	searchRepo := NewSearchRepository(pool)
	ctx := context.Background()

	token := fmt.Sprintf("orggratuito%d", time.Now().UnixNano())
	mk := func(ext string, typ models.ItemType, src models.ItemSource, sourceData string) *models.CatalogItem {
		return &models.CatalogItem{
			ExternalID:     token + "-" + ext,
			Source:         src,
			Type:           typ,
			Title:          "Item " + ext + " " + token,
			Organization:   token,
			Status:         models.StatusActive,
			Tags:           []string{},
			Bairros:        []string{},
			TargetAudience: json.RawMessage(`{}`),
			SourceData:     json.RawMessage(sourceData),
		}
	}
	items := []*models.CatalogItem{
		mk("curso-gratis-1", models.TypeCourse, models.SourceCourses, `{"gratuito":true,"turno":"NOITE"}`),
		mk("curso-gratis-2", models.TypeCourse, models.SourceCourses, `{"gratuito":true,"turno":"MANHA"}`),
		mk("curso-pago", models.TypeCourse, models.SourceCourses, `{"gratuito":false,"turno":"NOITE"}`),
		// Fonte antiga ou curso ainda não ressincronizado: sem o campo, ou null.
		mk("curso-sem-campo", models.TypeCourse, models.SourceCourses, `{"turno":"NOITE"}`),
		mk("curso-nulo", models.TypeCourse, models.SourceCourses, `{"gratuito":null}`),
		// O custo de serviço, vaga e MEI não vem do app-go-api: nunca restringidos.
		mk("servico", models.TypeService, models.SourceSalesForce, `{}`),
		mk("vaga", models.TypeJob, models.SourceJobs, `{"gratuito":false}`),
		mk("mei", models.TypeMEIOpportunity, models.SourceMEI, `{}`),
	}
	exts := make([]string, len(items))
	for i, it := range items {
		exts[i] = it.ExternalID
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM catalog_items WHERE external_id = ANY($1::text[])`, exts)
	})
	if _, err := itemRepo.UpsertBatch(ctx, items); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	course := []models.ItemType{models.TypeCourse}
	cases := []struct {
		name    string
		types   []models.ItemType
		filters models.SearchFilters
		want    []string
	}{
		{"gratuito true", course, models.SearchFilters{Gratuito: boolPtr(true)}, []string{"curso-gratis-1", "curso-gratis-2"}},
		{"gratuito false", course, models.SearchFilters{Gratuito: boolPtr(false)}, []string{"curso-pago"}},
		{"sem o parâmetro devolve todos os cursos", course, models.SearchFilters{},
			[]string{"curso-gratis-1", "curso-gratis-2", "curso-nulo", "curso-pago", "curso-sem-campo"}},
		{"combinado com turno", course, models.SearchFilters{Gratuito: boolPtr(true), Turno: "noturno"}, []string{"curso-gratis-1"}},
		{"pago e turno", course, models.SearchFilters{Gratuito: boolPtr(false), Turno: "manha"}, nil},
		{"sem types, gratuito true tira só os cursos que não são gratuitos", nil, models.SearchFilters{Gratuito: boolPtr(true)},
			[]string{"curso-gratis-1", "curso-gratis-2", "mei", "servico", "vaga"}},
		{"sem types, gratuito false mantém serviço, vaga e MEI", nil, models.SearchFilters{Gratuito: boolPtr(false)},
			[]string{"curso-pago", "mei", "servico", "vaga"}},
		{"serviço não é restringido", []models.ItemType{models.TypeService}, models.SearchFilters{Gratuito: boolPtr(false)}, []string{"servico"}},
		{"vaga não é restringida", []models.ItemType{models.TypeJob}, models.SearchFilters{Gratuito: boolPtr(true)}, []string{"vaga"}},
		{"MEI não é restringido", []models.ItemType{models.TypeMEIOpportunity}, models.SearchFilters{Gratuito: boolPtr(true)}, []string{"mei"}},
	}
	// /api/public/search usa a busca híbrida, que repete o WHERE nas CTEs fts e sem.
	queryVec := testVectorLiteral(1, 0)
	searchers := map[string]func(req *models.SearchRequest) ([]*SearchResult, int, error){
		"fts": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.Search(ctx, req)
		},
		"híbrida": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybrid(ctx, req, queryVec)
		},
		"hyde": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybridWithHyDE(ctx, req, queryVec, queryVec)
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.filters
			f.Orgao = token
			for name, search := range searchers {
				// A híbrida precisa de texto de busca; a FTS roda também sem ele.
				qs := []string{token}
				if name == "fts" {
					qs = []string{"", token}
				}
				for _, q := range qs {
					results, total, err := search(&models.SearchRequest{
						Q: q, Types: tc.types, Filters: f, Page: 1, PerPage: 50,
					})
					if err != nil {
						t.Fatalf("%s (q=%q): %v", name, q, err)
					}
					var got []string
					for _, r := range results {
						got = append(got, strings.TrimPrefix(r.Item.ExternalID, token+"-"))
					}
					sort.Strings(got)
					if fmt.Sprint(got) != fmt.Sprint(tc.want) || total != len(tc.want) {
						t.Fatalf("%s (q=%q): got %v (total %d), want %v", name, q, got, total, tc.want)
					}
				}
			}
		})
	}
}

// DEV-575: o SQL dos filtros roda de verdade contra o Postgres e devolve só os
// itens que casam; os outros tipos não são afetados pelos filtros de curso/vaga.
func TestSearch_FiltrosDeCursoEVaga(t *testing.T) {
	pool := testCatalogPool(t)
	itemRepo := NewCatalogItemRepository(pool)
	searchRepo := NewSearchRepository(pool)
	ctx := context.Background()

	token := fmt.Sprintf("orgfiltros%d", time.Now().UnixNano())
	mk := func(ext string, typ models.ItemType, src models.ItemSource, sourceData string) *models.CatalogItem {
		return &models.CatalogItem{
			ExternalID:     token + "-" + ext,
			Source:         src,
			Type:           typ,
			Title:          "Item " + ext + " " + token,
			Organization:   token,
			Status:         models.StatusActive,
			Tags:           []string{},
			Bairros:        []string{},
			TargetAudience: json.RawMessage(`{}`),
			SourceData:     json.RawMessage(sourceData),
		}
	}
	items := []*models.CatalogItem{
		mk("curso-noite", models.TypeCourse, models.SourceCourses, `{"turno":"NOITE"}`),
		mk("curso-manha", models.TypeCourse, models.SourceCourses, `{"turno":"MANHA"}`),
		mk("vaga-clt", models.TypeJob, models.SourceJobs,
			`{"regime_contratacao":{"descricao":"CLT"},"modelo_trabalho":{"descricao":"Híbrido"},"acessibilidade_pcd":"exclusivo_pcd","valor_vaga":3000}`),
		mk("vaga-temp", models.TypeJob, models.SourceJobs,
			`{"regime_contratacao":{"descricao":"Temporário"},"modelo_trabalho":{"descricao":"Presencial"},"acessibilidade_pcd":"preferencial_pcd","valor_vaga":5000}`),
		mk("vaga-pj", models.TypeJob, models.SourceJobs,
			`{"regime_contratacao":{"descricao":"PJ"},"modelo_trabalho":{"descricao":"Remoto"},"valor_vaga":10000}`),
		mk("vaga-sem-valor", models.TypeJob, models.SourceJobs, `{"valor_vaga":0}`),
		mk("vaga-valor-texto", models.TypeJob, models.SourceJobs, `{"valor_vaga":"a combinar"}`),
		mk("servico", models.TypeService, models.SourceSalesForce, `{}`),
	}
	exts := make([]string, len(items))
	for i, it := range items {
		exts[i] = it.ExternalID
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM catalog_items WHERE external_id = ANY($1::text[])`, exts)
	})
	if _, err := itemRepo.UpsertBatch(ctx, items); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	course := []models.ItemType{models.TypeCourse}
	job := []models.ItemType{models.TypeJob}
	cases := []struct {
		name    string
		types   []models.ItemType
		filters models.SearchFilters
		want    []string
	}{
		{"turno do contrato", course, models.SearchFilters{Turno: "noturno"}, []string{"curso-noite"}},
		{"turno gravado", course, models.SearchFilters{Turno: "manha"}, []string{"curso-manha"}},
		{"turno inventado", course, models.SearchFilters{Turno: "VALOR-INEXISTENTE-XYZ"}, nil},
		{"regime sem acento", job, models.SearchFilters{RegimeContratacao: "temporario"}, []string{"vaga-temp"}},
		{"regime caixa baixa", job, models.SearchFilters{RegimeContratacao: "clt"}, []string{"vaga-clt"}},
		{"regime inventado", job, models.SearchFilters{RegimeContratacao: "VALOR-INEXISTENTE-XYZ"}, nil},
		{"modelo sem acento", job, models.SearchFilters{ModeloTrabalho: "hibrido"}, []string{"vaga-clt"}},
		{"modelo remoto", job, models.SearchFilters{ModeloTrabalho: "Remoto"}, []string{"vaga-pj"}},
		{"modelo inventado", job, models.SearchFilters{ModeloTrabalho: "VALOR-INEXISTENTE-XYZ"}, nil},
		{"pcd exclusivo", job, models.SearchFilters{PCD: boolPtr(true)}, []string{"vaga-clt"}},
		{"pcd não exclusivo", job, models.SearchFilters{PCD: boolPtr(false)},
			[]string{"vaga-pj", "vaga-sem-valor", "vaga-temp", "vaga-valor-texto"}},
		{"até 2 SM", job, models.SearchFilters{FaixaSalarial: models.FaixaSalarialAte2SM}, []string{"vaga-clt"}},
		{"2 a 4 SM", job, models.SearchFilters{FaixaSalarial: models.FaixaSalarial2a4SM}, []string{"vaga-temp"}},
		{"acima de 4 SM", job, models.SearchFilters{FaixaSalarial: models.FaixaSalarialAcima4SM}, []string{"vaga-pj"}},
		{"combinados", job, models.SearchFilters{RegimeContratacao: "CLT", ModeloTrabalho: "híbrido", PCD: boolPtr(true), FaixaSalarial: models.FaixaSalarialAte2SM},
			[]string{"vaga-clt"}},
		{"sem types, filtro de curso não restringe outros tipos", nil, models.SearchFilters{Turno: "noturno"},
			[]string{"curso-noite", "servico", "vaga-clt", "vaga-pj", "vaga-sem-valor", "vaga-temp", "vaga-valor-texto"}},
		{"sem types, filtro de vaga não restringe outros tipos", nil, models.SearchFilters{RegimeContratacao: "PJ"},
			[]string{"curso-manha", "curso-noite", "servico", "vaga-pj"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.filters
			f.Orgao = token
			for _, q := range []string{"", token} {
				results, total, err := searchRepo.Search(ctx, &models.SearchRequest{
					Q: q, Types: tc.types, Filters: f, Page: 1, PerPage: 50,
				})
				if err != nil {
					t.Fatalf("search (q=%q): %v", q, err)
				}
				var got []string
				for _, r := range results {
					got = append(got, strings.TrimPrefix(r.Item.ExternalID, token+"-"))
				}
				sort.Strings(got)
				if fmt.Sprint(got) != fmt.Sprint(tc.want) || total != len(tc.want) {
					t.Fatalf("q=%q: got %v (total %d), want %v", q, got, total, tc.want)
				}
			}
		})
	}
}

// DEV-1033: tema só restringe serviços e compara com o tema da Carta (slug ou
// nome), nunca com as tags.
func TestBuildFilterClauses_Tema(t *testing.T) {
	sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Tema: "  Saúde "}}, 3)
	for _, want := range []string{
		"(ci.type <> 'service' OR (",
		"ci.theme_slug = lower(unaccent($3))",
		"lower(unaccent(btrim(ci.source_data->>'themeName'))) = lower(unaccent($3))",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("cláusula sem %q:\n%s", want, sql)
		}
	}
	if strings.Contains(sql, "ci.tags") {
		t.Errorf("tema não pode mais comparar com as tags:\n%s", sql)
	}
	if fmt.Sprint(args) != fmt.Sprint([]interface{}{"Saúde"}) {
		t.Errorf("args = %v, want [Saúde]", args)
	}
	if next != 4 {
		t.Errorf("next = %d, want 4 (o mesmo $3 serve às duas comparações)", next)
	}

	// Vazio e só espaços não acrescentam cláusula.
	base, baseArgs, baseNext := buildFilterClauses(&models.SearchRequest{}, 1)
	for _, tema := range []string{"", "   "} {
		sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Tema: tema}}, 1)
		if sql != base || len(args) != len(baseArgs) || next != baseNext {
			t.Errorf("tema=%q alterou o WHERE: %q %v", tema, sql, args)
		}
	}
}

// DEV-1033: o SQL do tema roda de verdade contra o Postgres: o slug do tema (o
// que /api/public/themes e metadata.themeSlug expõem) e o nome dele, sem
// diferenciar caixa nem acento, filtram serviços; tag de custo, subtema ou
// sigla não; e os outros tipos nunca são restringidos.
func TestSearch_FiltroTema(t *testing.T) {
	pool := testCatalogPool(t)
	itemRepo := NewCatalogItemRepository(pool)
	searchRepo := NewSearchRepository(pool)
	ctx := context.Background()

	token := fmt.Sprintf("orgtema%d", time.Now().UnixNano())
	mk := func(ext string, typ models.ItemType, src models.ItemSource, themeSlug, sourceData string, tags ...string) *models.CatalogItem {
		return &models.CatalogItem{
			ExternalID:     token + "-" + ext,
			Source:         src,
			Type:           typ,
			Title:          "Item " + ext + " " + token,
			Organization:   token,
			Status:         models.StatusActive,
			Tags:           tags,
			Bairros:        []string{},
			TargetAudience: json.RawMessage(`{}`),
			SourceData:     json.RawMessage(sourceData),
			ThemeSlug:      themeSlug,
		}
	}
	items := []*models.CatalogItem{
		mk("saude-1", models.TypeService, models.SourceSalesForce, "saude",
			`{"themeSlug":"saude","themeName":"Saúde"}`, "Saúde", "Vacinação", "Gratuito", "SMS"),
		mk("saude-2", models.TypeService, models.SourceSalesForce, "saude",
			`{"themeSlug":"saude","themeName":"Saúde"}`, "Saúde", "Consultas", "R$ 10,00"),
		mk("educacao", models.TypeService, models.SourceSalesForce, "educacao",
			`{"themeSlug":"educacao","themeName":"Educação"}`, "Educação", "Matrícula", "Gratuito", "SME"),
		mk("meio-ambiente", models.TypeService, models.SourceSalesForce, "meio-ambiente",
			`{"themeSlug":"meio-ambiente","themeName":"Meio Ambiente"}`, "Meio Ambiente", "Poda", "Gratuito"),
		// Tributos tem a tag Saúde e o subtema IPTU só como texto: não é do tema Saúde.
		mk("tributos", models.TypeService, models.SourceSalesForce, "tributos",
			`{"themeSlug":"tributos","themeName":"Tributos"}`, "Tributos", "IPTU", "Gratuito", "Saúde"),
		// Serviço sem tema na Carta nunca casa um tema, nem por tag.
		mk("sem-tema", models.TypeService, models.SourceSalesForce, "", `{}`, "Saúde", "IPTU"),
		mk("curso-1", models.TypeCourse, models.SourceCourses, "", `{}`, "Saúde"),
		mk("curso-2", models.TypeCourse, models.SourceCourses, "", `{}`),
		mk("vaga", models.TypeJob, models.SourceJobs, "", `{}`),
		mk("mei", models.TypeMEIOpportunity, models.SourceMEI, "", `{}`),
	}
	exts := make([]string, len(items))
	for i, it := range items {
		exts[i] = it.ExternalID
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM catalog_items WHERE external_id = ANY($1::text[])`, exts)
	})
	if _, err := itemRepo.UpsertBatch(ctx, items); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	service := []models.ItemType{models.TypeService}
	course := []models.ItemType{models.TypeCourse}
	job := []models.ItemType{models.TypeJob}
	mei := []models.ItemType{models.TypeMEIOpportunity}
	allServices := []string{"educacao", "meio-ambiente", "saude-1", "saude-2", "sem-tema", "tributos"}
	cases := []struct {
		name  string
		types []models.ItemType
		tema  string
		want  []string
	}{
		{"slug do tema", service, "saude", []string{"saude-1", "saude-2"}},
		{"slug com hífen", service, "meio-ambiente", []string{"meio-ambiente"}},
		{"slug em maiúsculas", service, "SAUDE", []string{"saude-1", "saude-2"}},
		{"slug com espaços nas pontas", service, "  educacao ", []string{"educacao"}},
		{"nome com acento", service, "Saúde", []string{"saude-1", "saude-2"}},
		{"nome sem acento", service, "educacao", []string{"educacao"}},
		{"nome com acento e caixa baixa", service, "saúde", []string{"saude-1", "saude-2"}},
		{"nome com espaço", service, "Meio Ambiente", []string{"meio-ambiente"}},
		{"nome do tema em maiúsculas", service, "EDUCAÇÃO", []string{"educacao"}},
		{"subtema (tag) não é tema", service, "IPTU", nil},
		{"custo (tag) não é tema", service, "Gratuito", nil},
		{"sigla (tag) não é tema", service, "SMS", nil},
		{"tema inexistente", service, "VALOR-INEXISTENTE-XYZ", nil},
		{"tema só com espaços não filtra", service, "   ", allServices},
		{"curso não é restringido pelo slug", course, "saude", []string{"curso-1", "curso-2"}},
		{"curso não é restringido por tema inexistente", course, "VALOR-INEXISTENTE-XYZ", []string{"curso-1", "curso-2"}},
		{"vaga não é restringida", job, "saude", []string{"vaga"}},
		{"oportunidade MEI não é restringida", mei, "saude", []string{"mei"}},
		{"sem types, só os serviços são restringidos", nil, "saude",
			[]string{"curso-1", "curso-2", "mei", "saude-1", "saude-2", "vaga"}},
		{"sem types, tema inexistente tira só os serviços", nil, "VALOR-INEXISTENTE-XYZ",
			[]string{"curso-1", "curso-2", "mei", "vaga"}},
	}
	// /api/public/search usa a busca híbrida, que repete o WHERE nas CTEs fts e sem.
	queryVec := testVectorLiteral(1, 0)
	searchers := map[string]func(req *models.SearchRequest) ([]*SearchResult, int, error){
		"fts": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.Search(ctx, req)
		},
		"híbrida": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybrid(ctx, req, queryVec)
		},
		"hyde": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybridWithHyDE(ctx, req, queryVec, queryVec)
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, search := range searchers {
				// A híbrida precisa de texto de busca; a FTS roda também sem ele.
				qs := []string{token}
				if name == "fts" {
					qs = []string{"", token}
				}
				for _, q := range qs {
					results, total, err := search(&models.SearchRequest{
						Q: q, Types: tc.types, Filters: models.SearchFilters{Orgao: token, Tema: tc.tema},
						Page: 1, PerPage: 50,
					})
					if err != nil {
						t.Fatalf("%s (q=%q): %v", name, q, err)
					}
					var got []string
					for _, r := range results {
						got = append(got, strings.TrimPrefix(r.Item.ExternalID, token+"-"))
					}
					sort.Strings(got)
					if fmt.Sprint(got) != fmt.Sprint(tc.want) || total != len(tc.want) {
						t.Fatalf("%s (q=%q): got %v (total %d), want %v", name, q, got, total, tc.want)
					}
				}
			}
		})
	}
}

// DEV-1034: canal_atendimento lê os canais habilitados do serviço (source_data),
// só restringe serviços e não usa mais a modalidade derivada.
func TestBuildFilterClauses_CanalAtendimento(t *testing.T) {
	sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{CanalAtendimento: "  Presencial "}}, 3)
	for _, want := range []string{
		"(ci.type <> 'service' OR (",
		"ci.source_data->'channels'",
		"c->'enabled' = 'true'::jsonb",
		"lower(unaccent(btrim(c->>'type'))) = lower(unaccent($3))",
		"lower(unaccent(btrim(c->>'channelType'))) = lower(unaccent($3))",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("cláusula sem %q:\n%s", want, sql)
		}
	}
	if strings.Contains(sql, "ci.modalidade") {
		t.Errorf("canal_atendimento não pode mais comparar com a modalidade derivada:\n%s", sql)
	}
	if fmt.Sprint(args) != fmt.Sprint([]interface{}{"Presencial"}) {
		t.Errorf("args = %v, want [Presencial]", args)
	}
	if next != 4 {
		t.Errorf("next = %d, want 4 (o mesmo $3 serve às duas comparações)", next)
	}

	// Vazio e só espaços não acrescentam cláusula.
	base, baseArgs, baseNext := buildFilterClauses(&models.SearchRequest{}, 1)
	for _, canal := range []string{"", "   "} {
		sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{CanalAtendimento: canal}}, 1)
		if sql != base || len(args) != len(baseArgs) || next != baseNext {
			t.Errorf("canal_atendimento=%q alterou o WHERE: %q %v", canal, sql, args)
		}
	}

	// modalidade segue sendo a condição própria dela, sem misturar com o canal.
	sql, _, _ = buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Modalidade: "hibrido"}}, 1)
	if !strings.Contains(sql, "lower(unaccent(btrim(ci.modalidade))) = ANY($1::text[])") || strings.Contains(sql, "channels") {
		t.Errorf("modalidade mudou: %s", sql)
	}
}

// DEV-1097: os valores do contrato viram a lista dos valores gravados (sem
// substring), e outro valor segue casando por substring com o gravado.
func TestBuildFilterClauses_Modalidade(t *testing.T) {
	cases := []struct {
		name     string
		valor    string
		contains string
		args     []interface{}
	}{
		{"presencial", "presencial", "lower(unaccent(btrim(ci.modalidade))) = ANY($2::text[])",
			[]interface{}{[]string{"presencial"}}},
		{"digital", "Digital", "lower(unaccent(btrim(ci.modalidade))) = ANY($2::text[])",
			[]interface{}{[]string{"digital", "remoto", "online", "livre_formacao_online"}}},
		{"hibrido com acento e espaços", "  Híbrido ", "lower(unaccent(btrim(ci.modalidade))) = ANY($2::text[])",
			[]interface{}{[]string{"hibrido", "semipresencial"}}},
		{"remoto segue por substring", "remoto", "ci.modalidade ILIKE $2", []interface{}{"%remoto%"}},
		{"online segue por substring", " online", "ci.modalidade ILIKE $2", []interface{}{"%online%"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Modalidade: tc.valor}}, 2)
			if !strings.Contains(sql, tc.contains) {
				t.Errorf("cláusula sem %q:\n%s", tc.contains, sql)
			}
			if fmt.Sprint(args) != fmt.Sprint(tc.args) || next != 3 {
				t.Errorf("args = %v (next %d), want %v (next 3)", args, next, tc.args)
			}
		})
	}

	// Vazio e só espaços não acrescentam cláusula.
	base, baseArgs, baseNext := buildFilterClauses(&models.SearchRequest{}, 1)
	for _, valor := range []string{"", "   "} {
		sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Modalidade: valor}}, 1)
		if sql != base || len(args) != len(baseArgs) || next != baseNext {
			t.Errorf("modalidade=%q alterou o WHERE: %q %v", valor, sql, args)
		}
	}
}

// DEV-1097: o SQL da modalidade roda de verdade contra o Postgres em todas as
// buscas e os valores do contrato alcançam os quatro tipos: digital inclui o
// curso remoto ou online e a vaga remota, hibrido inclui Semipresencial, HIBRIDO
// e Híbrido (com acento), presencial não casa Semipresencial, e outro valor
// continua casando por substring.
func TestSearch_FiltroModalidade(t *testing.T) {
	pool := testCatalogPool(t)
	itemRepo := NewCatalogItemRepository(pool)
	searchRepo := NewSearchRepository(pool)
	ctx := context.Background()

	token := fmt.Sprintf("orgmodalidade%d", time.Now().UnixNano())
	mk := func(ext string, typ models.ItemType, src models.ItemSource, modalidade string) *models.CatalogItem {
		return &models.CatalogItem{
			ExternalID:     token + "-" + ext,
			Source:         src,
			Type:           typ,
			Title:          "Item " + ext + " " + token,
			Organization:   token,
			Modalidade:     modalidade,
			Status:         models.StatusActive,
			Tags:           []string{},
			Bairros:        []string{},
			TargetAudience: json.RawMessage(`{}`),
			SourceData:     json.RawMessage(`{}`),
		}
	}
	items := []*models.CatalogItem{
		// Carta: a modalidade derivada dos canais.
		mk("servico-presencial", models.TypeService, models.SourceSalesForce, "presencial"),
		mk("servico-digital", models.TypeService, models.SourceSalesForce, "digital"),
		mk("servico-hibrido", models.TypeService, models.SourceSalesForce, "hibrido"),
		mk("servico-sem-canais", models.TypeService, models.SourceSalesForce, ""),
		// Cursos: o enum do app-go-api, como ele grava.
		mk("curso-presencial", models.TypeCourse, models.SourceCourses, "Presencial"),
		mk("curso-presencial-maiusculo", models.TypeCourse, models.SourceCourses, "PRESENCIAL"),
		mk("curso-semipresencial", models.TypeCourse, models.SourceCourses, "Semipresencial"),
		mk("curso-remoto", models.TypeCourse, models.SourceCourses, "Remoto"),
		mk("curso-online", models.TypeCourse, models.SourceCourses, "ONLINE"),
		mk("curso-hibrido", models.TypeCourse, models.SourceCourses, "HIBRIDO"),
		mk("curso-livre-online", models.TypeCourse, models.SourceCourses, "LIVRE_FORMACAO_ONLINE"),
		// Vagas: o modelo_trabalho.descricao.
		mk("vaga-presencial", models.TypeJob, models.SourceJobs, "Presencial"),
		mk("vaga-remota", models.TypeJob, models.SourceJobs, "Remoto"),
		mk("vaga-hibrida", models.TypeJob, models.SourceJobs, "Híbrido"),
		mk("mei", models.TypeMEIOpportunity, models.SourceMEI, ""),
	}
	exts := make([]string, len(items))
	for i, it := range items {
		exts[i] = it.ExternalID
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM catalog_items WHERE external_id = ANY($1::text[])`, exts)
	})
	if _, err := itemRepo.UpsertBatch(ctx, items); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	course := []models.ItemType{models.TypeCourse}
	job := []models.ItemType{models.TypeJob}
	digital := []string{
		"curso-livre-online", "curso-online", "curso-remoto", "servico-digital", "vaga-remota",
	}
	hibrido := []string{"curso-hibrido", "curso-semipresencial", "servico-hibrido", "vaga-hibrida"}
	presencial := []string{
		"curso-presencial", "curso-presencial-maiusculo", "servico-presencial", "vaga-presencial",
	}
	cases := []struct {
		name    string
		types   []models.ItemType
		filters models.SearchFilters
		want    []string
	}{
		{"digital alcança os quatro tipos de fonte com vocabulário próprio", nil, models.SearchFilters{Modalidade: "digital"}, digital},
		{"hibrido alcança Semipresencial, HIBRIDO e Híbrido", nil, models.SearchFilters{Modalidade: "hibrido"}, hibrido},
		{"presencial não casa Semipresencial", nil, models.SearchFilters{Modalidade: "presencial"}, presencial},
		{"digital só nos cursos", course, models.SearchFilters{Modalidade: "digital"},
			[]string{"curso-livre-online", "curso-online", "curso-remoto"}},
		{"presencial só nos cursos", course, models.SearchFilters{Modalidade: "presencial"},
			[]string{"curso-presencial", "curso-presencial-maiusculo"}},
		{"hibrido só nos cursos", course, models.SearchFilters{Modalidade: "hibrido"},
			[]string{"curso-hibrido", "curso-semipresencial"}},
		{"digital nas vagas", job, models.SearchFilters{Modalidade: "digital"}, []string{"vaga-remota"}},
		{"hibrido nas vagas, com acento gravado", job, models.SearchFilters{Modalidade: "hibrido"}, []string{"vaga-hibrida"}},
		{"presencial nas vagas", job, models.SearchFilters{Modalidade: "presencial"}, []string{"vaga-presencial"}},
		{"caixa e espaços", nil, models.SearchFilters{Modalidade: "  DIGITAL "}, digital},
		{"acento no valor pedido", nil, models.SearchFilters{Modalidade: "Híbrido"}, hibrido},
		{"remoto segue por substring", nil, models.SearchFilters{Modalidade: "remoto"}, []string{"curso-remoto", "vaga-remota"}},
		{"online segue por substring", nil, models.SearchFilters{Modalidade: "online"}, []string{"curso-livre-online", "curso-online"}},
		{"semipresencial segue por substring", nil, models.SearchFilters{Modalidade: "semipresencial"}, []string{"curso-semipresencial"}},
		{"valor inexistente", nil, models.SearchFilters{Modalidade: "VALOR-INEXISTENTE-XYZ"}, nil},
		{"só espaços não filtra", course, models.SearchFilters{Modalidade: "   "},
			[]string{
				"curso-hibrido", "curso-livre-online", "curso-online", "curso-presencial",
				"curso-presencial-maiusculo", "curso-remoto", "curso-semipresencial",
			}},
		{"combina com o canal", []models.ItemType{models.TypeService}, models.SearchFilters{Modalidade: "hibrido", CanalAtendimento: "digital"}, nil},
	}
	// /api/public/search usa a busca híbrida, que repete o WHERE nas CTEs fts e sem.
	queryVec := testVectorLiteral(1, 0)
	searchers := map[string]func(req *models.SearchRequest) ([]*SearchResult, int, error){
		"fts": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.Search(ctx, req)
		},
		"híbrida": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybrid(ctx, req, queryVec)
		},
		"hyde": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybridWithHyDE(ctx, req, queryVec, queryVec)
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.filters
			f.Orgao = token
			for name, search := range searchers {
				// A híbrida precisa de texto de busca; a FTS roda também sem ele.
				qs := []string{token}
				if name == "fts" {
					qs = []string{"", token}
				}
				for _, q := range qs {
					results, total, err := search(&models.SearchRequest{
						Q: q, Types: tc.types, Filters: f, Page: 1, PerPage: 50,
					})
					if err != nil {
						t.Fatalf("%s (q=%q): %v", name, q, err)
					}
					var got []string
					for _, r := range results {
						got = append(got, strings.TrimPrefix(r.Item.ExternalID, token+"-"))
					}
					sort.Strings(got)
					if fmt.Sprint(got) != fmt.Sprint(tc.want) || total != len(tc.want) {
						t.Fatalf("%s (q=%q): got %v (total %d), want %v", name, q, got, total, tc.want)
					}
				}
			}
		})
	}
}

// DEV-1034: o SQL do canal roda de verdade contra o Postgres: um serviço com os
// dois canais aparece em presencial e em digital, só canal habilitado conta,
// telefone casa o subtipo (channelType) do canal digital, e os outros tipos nunca
// são restringidos.
func TestSearch_FiltroCanalAtendimento(t *testing.T) {
	pool := testCatalogPool(t)
	itemRepo := NewCatalogItemRepository(pool)
	searchRepo := NewSearchRepository(pool)
	ctx := context.Background()

	token := fmt.Sprintf("orgcanal%d", time.Now().UnixNano())
	mk := func(ext string, typ models.ItemType, src models.ItemSource, modalidade, sourceData string) *models.CatalogItem {
		return &models.CatalogItem{
			ExternalID:     token + "-" + ext,
			Source:         src,
			Type:           typ,
			Title:          "Item " + ext + " " + token,
			Organization:   token,
			Modalidade:     modalidade,
			Status:         models.StatusActive,
			Tags:           []string{},
			Bairros:        []string{},
			TargetAudience: json.RawMessage(`{}`),
			SourceData:     json.RawMessage(sourceData),
		}
	}
	items := []*models.CatalogItem{
		// Híbrido: a modalidade derivada é "hibrido", mas tem os dois canais.
		mk("hibrido", models.TypeService, models.SourceSalesForce, "hibrido",
			`{"channels":[{"type":"Presencial","enabled":true},{"type":"Digital","channelType":"Site","enabled":true}]}`),
		mk("presencial", models.TypeService, models.SourceSalesForce, "presencial",
			`{"channels":[{"type":"Presencial","enabled":true}]}`),
		mk("digital-site", models.TypeService, models.SourceSalesForce, "digital",
			`{"channels":[{"type":"Digital","channelType":"Site","enabled":true}]}`),
		mk("telefone", models.TypeService, models.SourceSalesForce, "digital",
			`{"channels":[{"type":"Digital","channelType":"Telefone","enabled":true},{"type":"Digital","channelType":"E-mail","enabled":true}]}`),
		// O canal digital está desabilitado: a modalidade derivada conta, o canal não.
		mk("digital-desabilitado", models.TypeService, models.SourceSalesForce, "hibrido",
			`{"channels":[{"type":"Presencial","enabled":true},{"type":"Digital","channelType":"E-mail","enabled":false}]}`),
		mk("so-desabilitado", models.TypeService, models.SourceSalesForce, "digital",
			`{"channels":[{"type":"Digital","channelType":"Telefone","enabled":false}]}`),
		mk("sem-canais", models.TypeService, models.SourceSalesForce, "", `{}`),
		mk("canais-vazios", models.TypeService, models.SourceSalesForce, "", `{"channels":[]}`),
		// Dado malformado do upstream não derruba a busca nem casa.
		mk("canais-nao-lista", models.TypeService, models.SourceSalesForce, "", `{"channels":"presencial"}`),
		mk("canais-malformados", models.TypeService, models.SourceSalesForce, "",
			`{"channels":[null,3,"presencial",{"type":null,"enabled":true},{"type":"Presencial","enabled":"true"},{"type":"Presencial"}]}`),
		mk("curso-1", models.TypeCourse, models.SourceCourses, "presencial", `{}`),
		mk("curso-2", models.TypeCourse, models.SourceCourses, "online", `{}`),
		mk("vaga", models.TypeJob, models.SourceJobs, "", `{}`),
		mk("mei", models.TypeMEIOpportunity, models.SourceMEI, "", `{}`),
	}
	exts := make([]string, len(items))
	for i, it := range items {
		exts[i] = it.ExternalID
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM catalog_items WHERE external_id = ANY($1::text[])`, exts)
	})
	if _, err := itemRepo.UpsertBatch(ctx, items); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	service := []models.ItemType{models.TypeService}
	course := []models.ItemType{models.TypeCourse}
	job := []models.ItemType{models.TypeJob}
	mei := []models.ItemType{models.TypeMEIOpportunity}
	allServices := []string{
		"canais-malformados", "canais-nao-lista", "canais-vazios", "digital-desabilitado", "digital-site",
		"hibrido", "presencial", "sem-canais", "so-desabilitado", "telefone",
	}
	cases := []struct {
		name    string
		types   []models.ItemType
		filters models.SearchFilters
		want    []string
	}{
		{"presencial inclui o híbrido", service, models.SearchFilters{CanalAtendimento: "presencial"},
			[]string{"digital-desabilitado", "hibrido", "presencial"}},
		{"digital inclui o híbrido e não o que só tem canal digital desabilitado", service, models.SearchFilters{CanalAtendimento: "digital"},
			[]string{"digital-site", "hibrido", "telefone"}},
		{"caixa e espaços", service, models.SearchFilters{CanalAtendimento: "  PRESENCIAL "},
			[]string{"digital-desabilitado", "hibrido", "presencial"}},
		{"acento no valor enviado", service, models.SearchFilters{CanalAtendimento: "Digitál"},
			[]string{"digital-site", "hibrido", "telefone"}},
		{"telefone casa o channelType habilitado, não o desabilitado", service,
			models.SearchFilters{CanalAtendimento: "telefone"}, []string{"telefone"}},
		{"subtipo site", service, models.SearchFilters{CanalAtendimento: "site"}, []string{"digital-site", "hibrido"}},
		{"subtipo e-mail habilitado", service, models.SearchFilters{CanalAtendimento: "e-mail"}, []string{"telefone"}},
		{"hibrido não é um canal", service, models.SearchFilters{CanalAtendimento: "hibrido"}, nil},
		{"canal inexistente", service, models.SearchFilters{CanalAtendimento: "VALOR-INEXISTENTE-XYZ"}, nil},
		{"só espaços não filtra", service, models.SearchFilters{CanalAtendimento: "   "}, allServices},
		{"curso não é restringido", course, models.SearchFilters{CanalAtendimento: "presencial"}, []string{"curso-1", "curso-2"}},
		{"curso não é restringido pelo digital", course, models.SearchFilters{CanalAtendimento: "digital"}, []string{"curso-1", "curso-2"}},
		{"curso não é restringido por canal inexistente", course, models.SearchFilters{CanalAtendimento: "VALOR-INEXISTENTE-XYZ"},
			[]string{"curso-1", "curso-2"}},
		{"vaga não é restringida", job, models.SearchFilters{CanalAtendimento: "telefone"}, []string{"vaga"}},
		{"oportunidade MEI não é restringida", mei, models.SearchFilters{CanalAtendimento: "telefone"}, []string{"mei"}},
		{"sem types, só os serviços são restringidos", nil, models.SearchFilters{CanalAtendimento: "presencial"},
			[]string{"curso-1", "curso-2", "digital-desabilitado", "hibrido", "mei", "presencial", "vaga"}},
		{"sem types, canal inexistente tira só os serviços", nil, models.SearchFilters{CanalAtendimento: "VALOR-INEXISTENTE-XYZ"},
			[]string{"curso-1", "curso-2", "mei", "vaga"}},
		// modalidade segue sendo a derivada dos canais e não muda com este filtro.
		{"modalidade hibrido segue derivada", service, models.SearchFilters{Modalidade: "hibrido"},
			[]string{"digital-desabilitado", "hibrido"}},
		{"canal e modalidade combinam", service, models.SearchFilters{CanalAtendimento: "digital", Modalidade: "hibrido"},
			[]string{"hibrido"}},
	}
	// /api/public/search usa a busca híbrida, que repete o WHERE nas CTEs fts e sem.
	queryVec := testVectorLiteral(1, 0)
	searchers := map[string]func(req *models.SearchRequest) ([]*SearchResult, int, error){
		"fts": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.Search(ctx, req)
		},
		"híbrida": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybrid(ctx, req, queryVec)
		},
		"hyde": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybridWithHyDE(ctx, req, queryVec, queryVec)
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, search := range searchers {
				// A híbrida precisa de texto de busca; a FTS roda também sem ele.
				qs := []string{token}
				if name == "fts" {
					qs = []string{"", token}
				}
				for _, q := range qs {
					f := tc.filters
					f.Orgao = token
					results, total, err := search(&models.SearchRequest{
						Q: q, Types: tc.types, Filters: f, Page: 1, PerPage: 50,
					})
					if err != nil {
						t.Fatalf("%s (q=%q): %v", name, q, err)
					}
					var got []string
					for _, r := range results {
						got = append(got, strings.TrimPrefix(r.Item.ExternalID, token+"-"))
					}
					sort.Strings(got)
					if fmt.Sprint(got) != fmt.Sprint(tc.want) || total != len(tc.want) {
						t.Fatalf("%s (q=%q): got %v (total %d), want %v", name, q, got, total, tc.want)
					}
				}
			}
		})
	}
}

// DEV-1037: segmento só restringe oportunidades MEI e compara com os códigos
// CNAE da oportunidade (source_data), nunca com as tags.
func TestBuildFilterClauses_Segmento(t *testing.T) {
	sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Segmento: "  8130300 "}}, 3)
	for _, want := range []string{
		"(ci.type <> 'mei_opportunity' OR (",
		"ci.source_data->'cnae_ids'",
		"btrim(cn.code) = $3",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("cláusula sem %q:\n%s", want, sql)
		}
	}
	if strings.Contains(sql, "ci.tags") {
		t.Errorf("segmento não pode mais comparar com as tags:\n%s", sql)
	}
	if fmt.Sprint(args) != fmt.Sprint([]interface{}{"8130300"}) {
		t.Errorf("args = %v, want [8130300]", args)
	}
	if next != 4 {
		t.Errorf("next = %d, want 4", next)
	}

	// Vazio e só espaços não acrescentam cláusula.
	base, baseArgs, baseNext := buildFilterClauses(&models.SearchRequest{}, 1)
	for _, segmento := range []string{"", "   "} {
		sql, args, next := buildFilterClauses(&models.SearchRequest{Filters: models.SearchFilters{Segmento: segmento}}, 1)
		if sql != base || len(args) != len(baseArgs) || next != baseNext {
			t.Errorf("segmento=%q alterou o WHERE: %q %v", segmento, sql, args)
		}
	}
}

// DEV-1037: o SQL do segmento roda de verdade contra o Postgres: só as
// oportunidades MEI são restringidas, pelo código CNAE que a fonte informa (a
// forma de pagamento, que também vai para as tags, não é segmento), dado
// malformado do upstream não derruba a busca nem casa, e serviços, cursos e vagas
// nunca são restringidos, mesmo com o código nas tags.
func TestSearch_FiltroSegmento(t *testing.T) {
	pool := testCatalogPool(t)
	itemRepo := NewCatalogItemRepository(pool)
	searchRepo := NewSearchRepository(pool)
	ctx := context.Background()

	token := fmt.Sprintf("orgsegmento%d", time.Now().UnixNano())
	mk := func(ext string, typ models.ItemType, src models.ItemSource, sourceData string, tags ...string) *models.CatalogItem {
		return &models.CatalogItem{
			ExternalID:     token + "-" + ext,
			Source:         src,
			Type:           typ,
			Title:          "Item " + ext + " " + token,
			Organization:   token,
			Status:         models.StatusActive,
			Tags:           tags,
			Bairros:        []string{},
			TargetAudience: json.RawMessage(`{}`),
			SourceData:     json.RawMessage(sourceData),
		}
	}
	items := []*models.CatalogItem{
		// As tags de uma oportunidade MEI são os CNAE e a forma de pagamento (mapMEI).
		mk("mei-jardim", models.TypeMEIOpportunity, models.SourceMEI,
			`{"cnae_ids":["8130300","8121400"],"forma_pagamento":"PIX"}`, "8130300", "8121400", "PIX"),
		mk("mei-limpeza", models.TypeMEIOpportunity, models.SourceMEI,
			`{"cnae_ids":["8121400"],"forma_pagamento":"DINHEIRO"}`, "8121400", "DINHEIRO"),
		// Dado malformado ou ausente do upstream não derruba a busca nem casa.
		mk("mei-sem-cnae", models.TypeMEIOpportunity, models.SourceMEI, `{"cnae_ids":null}`),
		mk("mei-cnae-vazio", models.TypeMEIOpportunity, models.SourceMEI, `{"cnae_ids":[]}`),
		mk("mei-cnae-nao-lista", models.TypeMEIOpportunity, models.SourceMEI, `{"cnae_ids":"8130300"}`),
		mk("mei-cnae-malformado", models.TypeMEIOpportunity, models.SourceMEI, `{"cnae_ids":[null,"","  ",{"a":1}]}`),
		mk("mei-sem-source-data", models.TypeMEIOpportunity, models.SourceMEI, `{}`),
		// O código nas tags dos outros tipos nunca os restringe.
		mk("servico-1", models.TypeService, models.SourceSalesForce, `{}`, "8130300", "PIX"),
		mk("servico-2", models.TypeService, models.SourceSalesForce, `{}`),
		mk("curso-1", models.TypeCourse, models.SourceCourses, `{}`, "8130300"),
		mk("curso-2", models.TypeCourse, models.SourceCourses, `{}`),
		mk("vaga-1", models.TypeJob, models.SourceJobs, `{}`, "PIX"),
		mk("vaga-2", models.TypeJob, models.SourceJobs, `{}`),
	}
	exts := make([]string, len(items))
	for i, it := range items {
		exts[i] = it.ExternalID
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM catalog_items WHERE external_id = ANY($1::text[])`, exts)
	})
	if _, err := itemRepo.UpsertBatch(ctx, items); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	mei := []models.ItemType{models.TypeMEIOpportunity}
	service := []models.ItemType{models.TypeService}
	course := []models.ItemType{models.TypeCourse}
	job := []models.ItemType{models.TypeJob}
	allMEI := []string{
		"mei-cnae-malformado", "mei-cnae-nao-lista", "mei-cnae-vazio", "mei-jardim", "mei-limpeza",
		"mei-sem-cnae", "mei-sem-source-data",
	}
	cases := []struct {
		name     string
		types    []models.ItemType
		segmento string
		want     []string
	}{
		{"código CNAE de uma oportunidade", mei, "8130300", []string{"mei-jardim"}},
		{"código CNAE de duas oportunidades", mei, "8121400", []string{"mei-jardim", "mei-limpeza"}},
		{"espaços nas pontas", mei, "  8130300 ", []string{"mei-jardim"}},
		{"forma de pagamento não é segmento", mei, "PIX", nil},
		{"forma de pagamento em minúsculas não é segmento", mei, "dinheiro", nil},
		{"código inexistente", mei, "9999999", nil},
		{"valor inexistente", mei, "VALOR-INEXISTENTE-XYZ", nil},
		{"código parcial não casa", mei, "81303", nil},
		{"só espaços não filtra", mei, "   ", allMEI},
		{"serviço não é restringido pelo código nas tags", service, "8130300", []string{"servico-1", "servico-2"}},
		{"serviço não é restringido por valor inexistente", service, "VALOR-INEXISTENTE-XYZ", []string{"servico-1", "servico-2"}},
		{"curso não é restringido pelo código nas tags", course, "8130300", []string{"curso-1", "curso-2"}},
		{"curso não é restringido por valor inexistente", course, "VALOR-INEXISTENTE-XYZ", []string{"curso-1", "curso-2"}},
		{"vaga não é restringida pela forma de pagamento nas tags", job, "PIX", []string{"vaga-1", "vaga-2"}},
		{"vaga não é restringida por valor inexistente", job, "VALOR-INEXISTENTE-XYZ", []string{"vaga-1", "vaga-2"}},
		{"sem types, só as oportunidades MEI são restringidas", nil, "8130300",
			[]string{"curso-1", "curso-2", "mei-jardim", "servico-1", "servico-2", "vaga-1", "vaga-2"}},
		{"sem types, valor inexistente tira só as oportunidades MEI", nil, "VALOR-INEXISTENTE-XYZ",
			[]string{"curso-1", "curso-2", "servico-1", "servico-2", "vaga-1", "vaga-2"}},
	}
	// /api/public/search usa a busca híbrida, que repete o WHERE nas CTEs fts e sem.
	queryVec := testVectorLiteral(1, 0)
	searchers := map[string]func(req *models.SearchRequest) ([]*SearchResult, int, error){
		"fts": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.Search(ctx, req)
		},
		"híbrida": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybrid(ctx, req, queryVec)
		},
		"hyde": func(req *models.SearchRequest) ([]*SearchResult, int, error) {
			return searchRepo.SearchHybridWithHyDE(ctx, req, queryVec, queryVec)
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, search := range searchers {
				// A híbrida precisa de texto de busca; a FTS roda também sem ele.
				qs := []string{token}
				if name == "fts" {
					qs = []string{"", token}
				}
				for _, q := range qs {
					results, total, err := search(&models.SearchRequest{
						Q: q, Types: tc.types, Filters: models.SearchFilters{Orgao: token, Segmento: tc.segmento},
						Page: 1, PerPage: 50,
					})
					if err != nil {
						t.Fatalf("%s (q=%q): %v", name, q, err)
					}
					var got []string
					for _, r := range results {
						got = append(got, strings.TrimPrefix(r.Item.ExternalID, token+"-"))
					}
					sort.Strings(got)
					if fmt.Sprint(got) != fmt.Sprint(tc.want) || total != len(tc.want) {
						t.Fatalf("%s (q=%q): got %v (total %d), want %v", name, q, got, total, tc.want)
					}
				}
			}
		})
	}
}
