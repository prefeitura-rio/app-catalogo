package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
	"github.com/prefeitura-rio/app-catalogo/internal/query"
)

type SearchRepository struct {
	db       *pgxpool.Pool
	floors   SemanticFloors
	observer SemanticObserver
}

func NewSearchRepository(db *pgxpool.Pool) *SearchRepository {
	return &SearchRepository{db: db}
}

// SemanticFloors são as similaridades de cosseno mínimas para um item entrar
// nas listas semânticas da busca híbrida: Query na do embedding da query, HyDE
// na do documento hipotético. Abaixo do piso o item não entra no RRF nem no
// total (DEV-601). Zero desliga o piso da lista.
type SemanticFloors struct {
	Query float64
	HyDE  float64
}

// WithSemanticFloors define os pisos das listas semânticas e devolve r.
func (r *SearchRepository) WithSemanticFloors(floors SemanticFloors) *SearchRepository {
	r.floors = floors
	return r
}

// Listas semânticas da busca híbrida, como aparecem em SemanticObservation.List.
const (
	SemanticListQuery = "query"
	SemanticListHyDE  = "hyde"
)

// SemanticObservation é a melhor similaridade de cosseno (1 - menor distância)
// de uma lista semântica numa busca híbrida, medida antes do piso: é o dado de
// calibração dos pisos (DEV-601). FTSMatch diz se algum item casou o FTS na
// mesma busca, o que separa as buscas com termo reconhecido das sem.
type SemanticObservation struct {
	List           string
	FTSMatch       bool
	BestSimilarity float64
}

// SemanticObserver recebe as observações das listas semânticas.
type SemanticObserver func(SemanticObservation)

// WithSemanticObserver define quem recebe a melhor similaridade de cada lista
// semântica das buscas híbridas e devolve r. A observação é feita uma vez por
// busca, na primeira página (as demais repetiriam a mesma busca); lista vazia
// (nenhum item com embedding nos filtros) não é observada.
func (r *SearchRepository) WithSemanticObserver(observer SemanticObserver) *SearchRepository {
	r.observer = observer
	return r
}

// maxCosineDistance converte o piso de similaridade na distância de cosseno
// máxima do pgvector (<=>, entre 0 e 2). Piso zero ou negativo desliga o corte:
// a distância máxima vira 2, que todo vetor atende.
func maxCosineDistance(minSimilarity float64) float64 {
	if minSimilarity <= 0 {
		return 2
	}
	return 1 - minSimilarity
}

type SearchResult struct {
	Item     *models.CatalogItem
	Rank     float64
	Headline string
}

// acessibilidadeExclusivoPCD é o valor de acessibilidade_pcd (app-go-api) das
// vagas exclusivas para PCD, as únicas que pcd=true devolve (openapi.yaml).
const acessibilidadeExclusivoPCD = "exclusivo_pcd"

// jobSalaryExpr lê valor_vaga sem quebrar a query quando o valor não é número.
const jobSalaryExpr = "(CASE WHEN jsonb_typeof(ci.source_data->'valor_vaga') = 'number' THEN (ci.source_data->'valor_vaga')::float8 END)"

// serviceChannelCond (fmt: o índice do parâmetro) é verdadeira quando o serviço
// tem um canal habilitado cujo tipo ou subtipo é o valor do parâmetro. channels
// que não é lista (dado malformado do upstream) conta como sem canais, e só o
// literal true habilita o canal: nem ausente, nem texto.
const serviceChannelCond = `EXISTS (
			SELECT 1
			FROM jsonb_array_elements(CASE WHEN jsonb_typeof(ci.source_data->'channels') = 'array'
				THEN ci.source_data->'channels' ELSE '[]'::jsonb END) AS ch(c)
			WHERE c->'enabled' = 'true'::jsonb
				AND (lower(unaccent(btrim(c->>'type'))) = lower(unaccent($%[1]d))
					OR lower(unaccent(btrim(c->>'channelType'))) = lower(unaccent($%[1]d)))
		)`

// meiCNAECond (fmt: o índice do parâmetro) é verdadeira quando a oportunidade
// MEI tem o código do parâmetro entre os cnae_ids que o app-go-api informa.
// cnae_ids que não é lista (dado malformado do upstream) conta como sem códigos;
// elemento nulo ou vazio nunca casa.
const meiCNAECond = `EXISTS (
			SELECT 1
			FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(ci.source_data->'cnae_ids') = 'array'
				THEN ci.source_data->'cnae_ids' ELSE '[]'::jsonb END) AS cn(code)
			WHERE btrim(cn.code) = $%[1]d
		)`

// onlyForType aplica cond só aos itens do tipo t; os demais tipos passam.
func onlyForType(t models.ItemType, cond string) string {
	return fmt.Sprintf("(ci.type <> '%s' OR (%s))", t, cond)
}

// searchEligibleWhere devolve o WHERE base de todas as buscas: item ativo, não
// removido e vigente (inForceSQL), seguido dos filtros dinâmicos de filterSQL.
func searchEligibleWhere(filterSQL string) string {
	return `
		ci.status = 'active'
		AND ci.deleted_at IS NULL
		AND ` + inForceSQL("ci.") + `
		` + filterSQL
}

// buildFilterClauses constrói as cláusulas WHERE dinâmicas para os filtros do SearchRequest.
// startIdx é o índice do primeiro parâmetro posicional ($N) a ser usado.
// Retorna (cláusulas AND, args, próximo índice livre).
func buildFilterClauses(req *models.SearchRequest, startIdx int) (string, []interface{}, int) {
	var clauses []string
	var args []interface{}
	idx := startIdx

	// Itens legados do Typesense (fonte desligada) seguem fora da busca; a Carta vem do SalesForce/CloudHub.
	clauses = append(clauses, fmt.Sprintf("ci.source <> '%s'", models.SourceTypesense))

	if len(req.Types) > 0 {
		typeStrs := make([]string, len(req.Types))
		for i, t := range req.Types {
			typeStrs[i] = string(t)
		}
		clauses = append(clauses, fmt.Sprintf("ci.type = ANY($%d::item_type[])", idx))
		args = append(args, typeStrs)
		idx++
	}
	if req.Filters.Bairro != "" {
		clauses = append(clauses, fmt.Sprintf("$%d = ANY(ci.bairros)", idx))
		args = append(args, req.Filters.Bairro)
		idx++
	}
	if req.Filters.Orgao != "" {
		clauses = append(clauses, fmt.Sprintf("ci.organization ILIKE $%d", idx))
		args = append(args, "%"+req.Filters.Orgao+"%")
		idx++
	}
	// Os valores do contrato (presencial, digital, hibrido) valem para os quatro
	// tipos, cada fonte com o seu vocabulário: o filtro traduz o valor pedido para
	// os valores gravados (models.ModalidadeEquivalentes), sem diferenciar caixa e
	// acento e sem substring (Semipresencial não é presencial). Outro valor
	// (remoto, online) continua casando por substring com o que está gravado
	// (DEV-1097).
	if modalidade := strings.TrimSpace(req.Filters.Modalidade); modalidade != "" {
		if values, ok := models.ModalidadeEquivalentes(modalidade); ok {
			clauses = append(clauses, fmt.Sprintf("lower(unaccent(btrim(ci.modalidade))) = ANY($%d::text[])", idx))
			args = append(args, values)
		} else {
			clauses = append(clauses, fmt.Sprintf("ci.modalidade ILIKE $%d", idx))
			args = append(args, "%"+modalidade+"%")
		}
		idx++
	}
	// O tema é o da Carta (catalog_items.theme_slug, o que /api/public/themes e
	// metadata.themeSlug expõem), não uma tag: as tags misturam tema, subtema,
	// custo e sigla do órgão. Aceita o slug ou o nome do tema, sem diferenciar
	// maiúsculas nem acentos, e só restringe serviços (DEV-1033).
	if tema := strings.TrimSpace(req.Filters.Tema); tema != "" {
		clauses = append(clauses, onlyForType(models.TypeService, fmt.Sprintf(
			"ci.theme_slug = lower(unaccent($%[1]d)) OR lower(unaccent(btrim(ci.source_data->>'themeName'))) = lower(unaccent($%[1]d))", idx)))
		args = append(args, tema)
		idx++
	}
	// O canal é lido dos canais habilitados do serviço (source_data->'channels'),
	// não da modalidade, que é um valor único derivado deles e esconde o serviço
	// que tem os dois canais. Compara o tipo (Presencial, Digital) ou o subtipo
	// (Telefone, WhatsApp, E-mail, Site) do canal, sem diferenciar maiúsculas nem
	// acentos, e só restringe serviços (DEV-1034).
	if canal := strings.TrimSpace(req.Filters.CanalAtendimento); canal != "" {
		clauses = append(clauses, onlyForType(models.TypeService, fmt.Sprintf(serviceChannelCond, idx)))
		args = append(args, canal)
		idx++
	}
	// O segmento é o código CNAE da oportunidade MEI (source_data->'cnae_ids'):
	// o app-go-api não tem campo de segmento, e a atividade é o que classifica o
	// negócio. Não é uma tag: as tags de uma oportunidade MEI misturam os CNAE com
	// a forma de pagamento (PIX, DINHEIRO). Só restringe oportunidades MEI
	// (DEV-1037).
	if segmento := strings.TrimSpace(req.Filters.Segmento); segmento != "" {
		clauses = append(clauses, onlyForType(models.TypeMEIOpportunity, fmt.Sprintf(meiCNAECond, idx)))
		args = append(args, segmento)
		idx++
	}

	// Filtros de curso e de vaga leem o source_data gravado pelo sync do
	// app-go-api e só restringem o tipo deles (SearchFilters: filtros não
	// aplicáveis ao tipo são ignorados).
	// Gratuito compara com o gratuito que o app-go-api informa de cada curso
	// (DEV-1095). Curso sem a informação (ainda não ressincronizado) fica fora
	// de true e de false: a busca nunca afirma um custo que a fonte não deu.
	if req.Filters.Gratuito != nil {
		clauses = append(clauses, onlyForType(models.TypeCourse,
			fmt.Sprintf("ci.source_data->>'gratuito' = '%t'", *req.Filters.Gratuito)))
	}
	if turno := models.NormalizeTurno(req.Filters.Turno); turno != "" {
		clauses = append(clauses, onlyForType(models.TypeCourse,
			fmt.Sprintf("upper(ci.source_data->>'turno') = $%d", idx)))
		args = append(args, turno)
		idx++
	}
	if v := strings.TrimSpace(req.Filters.RegimeContratacao); v != "" {
		clauses = append(clauses, onlyForType(models.TypeJob,
			fmt.Sprintf("lower(unaccent(btrim(ci.source_data->'regime_contratacao'->>'descricao'))) = lower(unaccent($%d))", idx)))
		args = append(args, v)
		idx++
	}
	if v := strings.TrimSpace(req.Filters.ModeloTrabalho); v != "" {
		clauses = append(clauses, onlyForType(models.TypeJob,
			fmt.Sprintf("lower(unaccent(btrim(ci.source_data->'modelo_trabalho'->>'descricao'))) = lower(unaccent($%d))", idx)))
		args = append(args, v)
		idx++
	}
	if req.Filters.PCD != nil {
		cond := fmt.Sprintf("ci.source_data->>'acessibilidade_pcd' = '%s'", acessibilidadeExclusivoPCD)
		if !*req.Filters.PCD {
			cond = fmt.Sprintf("ci.source_data->>'acessibilidade_pcd' IS DISTINCT FROM '%s'", acessibilidadeExclusivoPCD)
		}
		clauses = append(clauses, onlyForType(models.TypeJob, cond))
	}
	if minExcl, maxIncl, ok := models.FaixaSalarialBounds(req.Filters.FaixaSalarial); ok {
		cond := fmt.Sprintf("%s > $%d::float8", jobSalaryExpr, idx)
		args = append(args, minExcl)
		idx++
		if maxIncl > 0 {
			cond += fmt.Sprintf(" AND %s <= $%d::float8", jobSalaryExpr, idx)
			args = append(args, maxIncl)
			idx++
		}
		clauses = append(clauses, onlyForType(models.TypeJob, cond))
	}

	sql := ""
	if len(clauses) > 0 {
		sql = "AND " + strings.Join(clauses, " AND ")
	}
	return sql, args, idx
}

// Ordenações da busca. Cada página é uma query própria com LIMIT/OFFSET, então a
// ordem precisa ser total: sem desempate único, linhas empatadas (ex.: o mesmo
// created_at gravado por lote no UpsertBatch, ou o mesmo rank) podem trocar de
// posição entre páginas, repetindo itens e omitindo outros. ci.id (PK) desempata.
const (
	searchOrderByRecency = "ORDER BY ci.created_at DESC, ci.id"
	searchOrderByRank    = "ORDER BY rank DESC, ci.id"
	hybridOrderByRRF     = "ORDER BY r.rrf_score DESC, ci.id"
)

// searchOrderBy devolve o ORDER BY de Search: por relevância quando há texto de
// busca, por recência quando não há.
func searchOrderBy(hasQuery bool) string {
	if hasQuery {
		return searchOrderByRank
	}
	return searchOrderByRecency
}

// Search executa busca FTS melhorada com ts_rank_cd + boost de similaridade de título.
// Usado como fallback quando embedding não está disponível.
func (r *SearchRepository) Search(ctx context.Context, req *models.SearchRequest) ([]*SearchResult, int, error) {
	filterSQL, filterArgs, _ := buildFilterClauses(req, 2) // $1 reservado para a query

	baseWhere := searchEligibleWhere(filterSQL)

	var rankExpr, headlineExpr, tsCondition, orderBy string
	var queryArg interface{}

	hasQuery := req.Q != ""

	if hasQuery {
		// ts_rank_cd com pesos {D,C,B,A} = {0.05, 0.1, 0.3, 2.0}
		rankExpr = `
			ts_rank_cd('{0.05,0.1,0.3,1.0}', ci.search_vector,
				websearch_to_tsquery('portuguese', unaccent($1)), 32)
			+ similarity(unaccent(lower(ci.title)), unaccent(lower($1))) * 0.3
		`
		headlineExpr = `
			ts_headline('portuguese',
				ci.title || ' ' || COALESCE(ci.short_desc, ''),
				websearch_to_tsquery('portuguese', unaccent($1)),
				'StartSel=<mark>,StopSel=</mark>,MaxFragments=2,MaxWords=15,MinWords=5'
			)
		`
		tsCondition = "AND ci.search_vector @@ websearch_to_tsquery('portuguese', unaccent($1))"
		orderBy = searchOrderBy(true)
		queryArg = req.Q
	} else {
		rankExpr = "1.0"
		headlineExpr = "''"
		tsCondition = ""
		orderBy = searchOrderBy(false)
	}

	// Quando não há query, os args dos filtros começam em $1 (não há $1 reservado para a query).
	// Quando há query, filtros começam em $2 (buildFilterClauses já foi chamado com startIdx=2).
	var countArgs []interface{}
	if hasQuery {
		countArgs = append([]interface{}{queryArg}, filterArgs...)
	} else {
		// Reconstrói filtros a partir de $1 já que não há queryArg
		filterSQL, filterArgs, _ = buildFilterClauses(req, 1)
		baseWhere = searchEligibleWhere(filterSQL)
		countArgs = filterArgs
	}

	countSQL := fmt.Sprintf(`
		SELECT COUNT(*) FROM catalog_items ci
		WHERE %s %s
	`, baseWhere, tsCondition)

	var total int
	if err := r.db.QueryRow(ctx, countSQL, countArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("search count: %w", err)
	}
	if total == 0 {
		return []*SearchResult{}, 0, nil
	}

	offset := (req.Page - 1) * req.PerPage
	mainArgs := append(countArgs, req.PerPage, offset)
	limitArgIdx := len(mainArgs) - 1 // índice do LIMIT (1-based)
	limitClause := fmt.Sprintf("LIMIT $%d OFFSET $%d", limitArgIdx, limitArgIdx+1)

	mainSQL := fmt.Sprintf(`
		SELECT
			ci.id, ci.external_id, ci.source, ci.type,
			ci.title, ci.description, ci.short_desc,
			ci.organization, ci.url, ci.image_url,
			ci.target_audience, ci.bairros, ci.modalidade,
			ci.status, ci.tags, ci.source_data,
			ci.valid_from, ci.valid_until, ci.source_updated_at,
			ci.created_at, ci.updated_at,
			(%s) AS rank,
			(%s) AS headline
		FROM catalog_items ci
		WHERE %s %s
		%s
		%s
	`, rankExpr, headlineExpr, baseWhere, tsCondition, orderBy, limitClause)

	results, err := r.scanResults(ctx, mainSQL, mainArgs)
	if err != nil {
		return nil, 0, err
	}
	return results, total, nil
}

// hybridFTSRank é o rank FTS das buscas híbridas: ts_rank_cd com pesos
// {D,C,B,A} sobre a query expandida ($1) + similaridade de título com a query
// crua ($2).
const hybridFTSRank = `ts_rank_cd('{0.05,0.1,0.3,1.0}', ci.search_vector,
					websearch_to_tsquery('portuguese', unaccent($1)), 32)
				+ similarity(unaccent(lower(ci.title)), unaccent(lower($2))) * 0.3`

// hybridFTSCTE devolve a CTE fts das buscas híbridas: as 50 linhas de maior rank
// FTS. Cada página é uma query própria com LIMIT/OFFSET, então o conjunto que
// entra no RRF precisa ser o mesmo em toda página: o ORDER BY antes do LIMIT 50
// escolhe as de maior rank (sem ele, o LIMIT pega 50 correspondências quaisquer)
// e ci.id desempata o ROW_NUMBER(), cuja posição pesa no RRF.
func hybridFTSCTE(where string) string {
	return fmt.Sprintf(`
		fts AS (
			SELECT
				ci.id,
				%[1]s AS score,
				ts_headline('portuguese',
					ci.title || ' ' || COALESCE(ci.short_desc, ''),
					websearch_to_tsquery('portuguese', unaccent($1)),
					'StartSel=<mark>,StopSel=</mark>,MaxFragments=2,MaxWords=15,MinWords=5'
				) AS headline,
				ROW_NUMBER() OVER (
					ORDER BY %[1]s DESC, ci.id
				) AS rn
			FROM catalog_items ci
			WHERE ci.search_vector @@ websearch_to_tsquery('portuguese', unaccent($1))
			  AND %[2]s
			ORDER BY rn
			LIMIT 50
		)`, hybridFTSRank, where)
}

// ErrSemanticSyntax é o erro das buscas híbridas quando q usa aspas ou exclusão
// numa sintaxe que o Go não lê com certeza (query.Scope.Supported falso): as
// listas semânticas não saberiam aplicar a restrição que o FTS aplica, então a
// busca é só FTS, que o Postgres interpreta sozinho.
var ErrSemanticSyntax = errors.New("sintaxe de q fora do subconjunto das listas semânticas")

// semanticRestrictionFmt (fmt: o índice do parâmetro) é a restrição que a
// sintaxe de q impõe às listas semânticas: as exclusões e as frases de q, lidas
// pelo mesmo websearch_to_tsquery e pelo mesmo search_vector do FTS. Restrição
// que o dicionário esvazia (só stopwords) não restringe, como o operando que o
// FTS descarta. As subconsultas não dependem da linha: o Postgres lê a query uma
// vez por busca.
const semanticRestrictionFmt = `(
				(SELECT numnode(websearch_to_tsquery('portuguese', unaccent($%[1]d::text)))) = 0
				OR ci.search_vector @@ (SELECT websearch_to_tsquery('portuguese', unaccent($%[1]d::text)))
			)`

// semanticListWhere devolve o WHERE das listas semânticas das buscas híbridas: o
// WHERE de todas as buscas (where) mais, quando q (a mesma query do FTS) tem
// exclusão ou frase, a restrição delas (DEV-1170). Sem elas, o item excluído
// voltaria pelas listas semânticas, que só aplicam o filtro de elegibilidade. A
// restrição vai num parâmetro próprio, no índice idx, que a busca precisa
// acrescentar aos args depois dos filtros; o próximo índice livre vem junto.
func semanticListWhere(where, q string, idx int) (string, []interface{}, int, error) {
	scope := query.ParseScope(q)
	if !scope.Supported {
		return "", nil, idx, ErrSemanticSyntax
	}
	if scope.Restriction == "" {
		return where, nil, idx, nil
	}
	restricted := where + "\n\t\tAND " + fmt.Sprintf(semanticRestrictionFmt, idx)
	return restricted, []interface{}{scope.Restriction}, idx + 1, nil
}

// hybridSemanticCTE devolve duas CTEs: name_knn, com os até 50 vizinhos mais
// próximos do vetor vectorParam (ex.: "$3") dentre os itens que atendem where, e
// a distância de cosseno de cada um, e name, com os vizinhos cuja distância não
// passa de maxDistParam (ex.: "$4", de maxCosineDistance): o piso de
// similaridade da lista (DEV-601). Como os vizinhos vêm em ordem de distância,
// cortar depois do LIMIT dá o mesmo conjunto que cortar antes; name_knn guarda a
// menor distância mesmo quando o piso esvazia a lista, para a observação de
// calibração. O where (inclusive a restrição de semanticListWhere) está na mesma
// consulta do LIMIT 50, então o item excluído não ocupa uma das 50 vagas; com o
// índice HNSW o filtro corre sobre os candidatos que o índice devolve, como os
// demais filtros da busca, e a lista pode vir com menos de 50 itens.
func hybridSemanticCTE(name, vectorParam, maxDistParam, where string) string {
	return fmt.Sprintf(`
		%[1]s_knn AS (
			SELECT
				ci.id,
				ci.embedding <=> %[2]s::vector AS dist
			FROM catalog_items ci
			WHERE ci.embedding IS NOT NULL
			  AND %[4]s
			ORDER BY ci.embedding <=> %[2]s::vector
			LIMIT 50
		),
		%[1]s AS (
			SELECT
				k.id,
				1.0 - k.dist AS score,
				ROW_NUMBER() OVER (ORDER BY k.dist) AS rn
			FROM %[1]s_knn k
			WHERE k.dist <= %[3]s::float8
		)`, name, vectorParam, maxDistParam, where)
}

// hybridStatsSQL e hydeStatsSQL são as colunas de calibração das buscas
// híbridas: a menor distância de cosseno de sem_knn e de hyde_knn (NULL com a
// lista vazia ou, na híbrida sem HyDE, sempre) e se a lista FTS tem algum item.
const (
	hybridStatsSQL = `(SELECT MIN(dist) FROM sem_knn)::float8 AS sem_best_dist,
			NULL::float8 AS hyde_best_dist,
			EXISTS (SELECT 1 FROM fts) AS fts_match`
	hydeStatsSQL = `(SELECT MIN(dist) FROM sem_knn)::float8 AS sem_best_dist,
			(SELECT MIN(dist) FROM hyde_knn)::float8 AS hyde_best_dist,
			EXISTS (SELECT 1 FROM fts) AS fts_match`
)

// hybridSearchCTEs monta as CTEs de SearchHybrid: fts + sem fundidas por RRF.
// where é o WHERE da lista FTS e semanticWhere o da lista semântica, que
// semanticListWhere monta acrescentando a restrição de q ao where. Args:
// $1=expandedQuery, $2=rawQuery(trigram), $3=vector, $4=distância máxima do
// vector, depois os filtros e a restrição.
func hybridSearchCTEs(where, semanticWhere string) string {
	return `
		WITH` + hybridFTSCTE(where) + `,` + hybridSemanticCTE("sem", "$3", "$4", semanticWhere) + `,
		rrf AS (
			SELECT
				COALESCE(f.id, s.id)     AS id,
				COALESCE(f.headline, '') AS headline,
				COALESCE(1.0 / (60.0 + f.rn), 0.0) * 1.0   -- peso FTS
				+ COALESCE(1.0 / (60.0 + s.rn), 0.0) * 2.0 AS rrf_score  -- peso semântico
			FROM fts f
			FULL OUTER JOIN sem s ON f.id = s.id
		)`
}

// hydeSearchCTEs monta as CTEs de SearchHybridWithHyDE: fts + sem + hyde
// fundidas por RRF. where e semanticWhere como em hybridSearchCTEs. Args:
// $1=expandedQ, $2=rawQ(trigram), $3=queryVec, $4=hydeVec, $5=distância máxima
// do queryVec, $6=distância máxima do hydeVec, depois os filtros e a restrição.
func hydeSearchCTEs(where, semanticWhere string) string {
	return `
		WITH` + hybridFTSCTE(where) + `,` + hybridSemanticCTE("sem", "$3", "$5", semanticWhere) + `,` +
		hybridSemanticCTE("hyde", "$4", "$6", semanticWhere) + `,
		rrf AS (
			SELECT
				COALESCE(f.id, s.id, h.id) AS id,
				COALESCE(f.headline, '')   AS headline,
				COALESCE(1.0 / (60.0 + f.rn), 0.0) * 1.0   -- FTS
				+ COALESCE(1.0 / (60.0 + s.rn), 0.0) * 2.0  -- query vec
				+ COALESCE(1.0 / (60.0 + h.rn), 0.0) * 1.5  -- hyde vec
				AS rrf_score
			FROM fts f
			FULL OUTER JOIN sem s ON f.id = s.id
			FULL OUTER JOIN hyde h ON COALESCE(f.id, s.id) = h.id
		)`
}

// hybridPageSQL devolve a página da lista RRF montada por ctes. COUNT(*) OVER ()
// é calculado antes do LIMIT/OFFSET: é o tamanho da lista inteira, que vira o
// total da resposta. stats são as colunas de calibração (hybridStatsSQL ou
// hydeStatsSQL), iguais em toda linha.
func hybridPageSQL(ctes, stats, limitClause string) string {
	return ctes + fmt.Sprintf(`
		SELECT
			ci.id, ci.external_id, ci.source, ci.type,
			ci.title, ci.description, ci.short_desc,
			ci.organization, ci.url, ci.image_url,
			ci.target_audience, ci.bairros, ci.modalidade,
			ci.status, ci.tags, ci.source_data,
			ci.valid_from, ci.valid_until, ci.source_updated_at,
			ci.created_at, ci.updated_at,
			r.rrf_score AS rank,
			r.headline,
			COUNT(*) OVER () AS rrf_total,
			%s
		FROM rrf r
		JOIN catalog_items ci ON ci.id = r.id
		%s
		%s
	`, stats, hybridOrderByRRF, limitClause)
}

// hybridCountSQL conta a lista RRF montada por ctes, com as colunas de
// calibração stats.
func hybridCountSQL(ctes, stats string) string {
	return ctes + `
		SELECT COUNT(*), ` + stats + ` FROM rrf
	`
}

// hybridStats são as colunas de calibração lidas de uma busca híbrida.
type hybridStats struct {
	semBestDist  *float64
	hydeBestDist *float64
	ftsMatch     bool
}

// observe entrega ao observer a melhor similaridade de cada lista não vazia.
func (r *SearchRepository) observe(st hybridStats) {
	if r.observer == nil {
		return
	}
	if st.semBestDist != nil {
		r.observer(SemanticObservation{List: SemanticListQuery, FTSMatch: st.ftsMatch, BestSimilarity: 1 - *st.semBestDist})
	}
	if st.hydeBestDist != nil {
		r.observer(SemanticObservation{List: SemanticListHyDE, FTSMatch: st.ftsMatch, BestSimilarity: 1 - *st.hydeBestDist})
	}
}

// searchHybridPage executa a página da busca híbrida e devolve os resultados e o
// total, que é o tamanho da lista RRF (o que a paginação alcança), não a
// contagem do FTS: essa pode passar do tamanho da lista (no máximo 50 por
// fonte) ou ser zero com itens semânticos na página. args termina com limit e
// offset. Uma página além do fim não traz linha com o total, então a lista é
// contada à parte; a primeira página vazia também, quando há observer, para ler
// as colunas de calibração (o piso pode ter esvaziado a lista).
func (r *SearchRepository) searchHybridPage(ctx context.Context, ctes, stats, limitClause string, args []interface{}, offset int) ([]*SearchResult, int, error) {
	var st hybridStats
	results, total, err := r.queryResults(ctx, hybridPageSQL(ctes, stats, limitClause), args, &st)
	if err != nil {
		return nil, 0, err
	}
	if len(results) == 0 && (offset > 0 || r.observer != nil) {
		countArgs := args[:len(args)-2] // sem limit e offset
		var count int64
		if err := r.db.QueryRow(ctx, hybridCountSQL(ctes, stats), countArgs...).
			Scan(&count, &st.semBestDist, &st.hydeBestDist, &st.ftsMatch); err != nil {
			return nil, 0, fmt.Errorf("hybrid search count: %w", err)
		}
		total = int(count)
	}
	if offset == 0 {
		r.observe(st)
	}
	return results, total, nil
}

// SearchHybrid executa busca híbrida: RRF entre FTS melhorado e busca vetorial.
// queryEmbedding é o embedding da query (gerado pelo GeminiEmbeddingClient).
// Pesos RRF: FTS=1.0, semântico=2.0, k=60. As exclusões e as frases de req.Q
// valem também na lista semântica (DEV-1170); sintaxe que o Go não lê devolve
// ErrSemanticSyntax.
func (r *SearchRepository) SearchHybrid(ctx context.Context, req *models.SearchRequest, queryEmbedding string) ([]*SearchResult, int, error) {
	// Args: $1=expandedQuery, $2=rawQuery(trigram), $3=vector, $4=distância máxima, $5...$N=filtros, [restrição de q,] $N+1=limit, $N+2=offset
	filterSQL, filterArgs, nextIdx := buildFilterClauses(req, 5) // FTS=$1, trigram=$2, vector=$3, piso=$4

	baseWhere := searchEligibleWhere(filterSQL)
	listWhere, restrictionArgs, nextIdx, err := semanticListWhere(baseWhere, req.Q, nextIdx)
	if err != nil {
		return nil, 0, fmt.Errorf("hybrid search: %w", err)
	}

	offset := (req.Page - 1) * req.PerPage

	mainArgs := make([]interface{}, 0, 4+len(filterArgs)+len(restrictionArgs)+2)
	mainArgs = append(mainArgs, req.Q, req.Q, queryEmbedding, maxCosineDistance(r.floors.Query))
	mainArgs = append(mainArgs, filterArgs...)
	mainArgs = append(mainArgs, restrictionArgs...)
	mainArgs = append(mainArgs, req.PerPage, offset)

	limitClause := fmt.Sprintf("LIMIT $%d OFFSET $%d", nextIdx, nextIdx+1)

	return r.searchHybridPage(ctx, hybridSearchCTEs(baseWhere, listWhere), hybridStatsSQL, limitClause, mainArgs, offset)
}

// SearchHybridWithHyDE executa busca com 3 listas no RRF: FTS + query_vec + hyde_vec.
// hydeEmbedding é o embedding do documento hipotético gerado pelo HyDE.
// Pesos: FTS=1.0, query_vec=2.0, hyde_vec=1.5. As exclusões e as frases de
// req.Q valem nas duas listas semânticas (DEV-1170), como em SearchHybrid.
func (r *SearchRepository) SearchHybridWithHyDE(ctx context.Context, req *models.SearchRequest, queryEmbedding, hydeEmbedding string) ([]*SearchResult, int, error) {
	// Args: $1=expandedQ, $2=rawQ(trigram), $3=queryVec, $4=hydeVec, $5/$6=distâncias máximas, $7...$N=filtros, [restrição de q,] $N+1=limit, $N+2=offset
	filterSQL, filterArgs, nextIdx := buildFilterClauses(req, 7)

	baseWhere := searchEligibleWhere(filterSQL)
	listWhere, restrictionArgs, nextIdx, err := semanticListWhere(baseWhere, req.Q, nextIdx)
	if err != nil {
		return nil, 0, fmt.Errorf("hyde search: %w", err)
	}

	offset := (req.Page - 1) * req.PerPage
	mainArgs := make([]interface{}, 0, 6+len(filterArgs)+len(restrictionArgs)+2)
	mainArgs = append(mainArgs, req.Q, req.Q, queryEmbedding, hydeEmbedding,
		maxCosineDistance(r.floors.Query), maxCosineDistance(r.floors.HyDE))
	mainArgs = append(mainArgs, filterArgs...)
	mainArgs = append(mainArgs, restrictionArgs...)
	mainArgs = append(mainArgs, req.PerPage, offset)

	limitClause := fmt.Sprintf("LIMIT $%d OFFSET $%d", nextIdx, nextIdx+1)

	return r.searchHybridPage(ctx, hydeSearchCTEs(baseWhere, listWhere), hydeStatsSQL, limitClause, mainArgs, offset)
}

func (r *SearchRepository) scanResults(ctx context.Context, sql string, args []interface{}) ([]*SearchResult, error) {
	results, _, err := r.queryResults(ctx, sql, args, nil)
	return results, err
}

// queryResults executa sql e lê os resultados. Com stats (busca híbrida), cada
// linha traz depois do headline uma coluna com o total da lista (COUNT(*) OVER
// ()), que é devolvida, e as colunas de calibração, lidas em stats; sem linhas,
// o total é zero e stats fica como está.
func (r *SearchRepository) queryResults(ctx context.Context, sql string, args []interface{}, stats *hybridStats) ([]*SearchResult, int, error) {
	rows, err := r.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("search query: %w", err)
	}
	defer rows.Close()

	var results []*SearchResult
	var total int
	for rows.Next() {
		var item models.CatalogItem
		var source, itemType, status string
		var rank float64
		var headline string
		var rowTotal int64

		dest := []interface{}{
			&item.ID, &item.ExternalID, &source, &itemType,
			&item.Title, &item.Description, &item.ShortDesc,
			&item.Organization, &item.URL, &item.ImageURL,
			&item.TargetAudience, &item.Bairros, &item.Modalidade,
			&status, &item.Tags, &item.SourceData,
			&item.ValidFrom, &item.ValidUntil, &item.SourceUpdatedAt,
			&item.CreatedAt, &item.UpdatedAt,
			&rank, &headline,
		}
		if stats != nil {
			dest = append(dest, &rowTotal, &stats.semBestDist, &stats.hydeBestDist, &stats.ftsMatch)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, 0, fmt.Errorf("search scan: %w", err)
		}
		if stats != nil {
			total = int(rowTotal)
		}
		item.Source = models.ItemSource(source)
		item.Type = models.ItemType(itemType)
		item.Status = models.ItemStatus(status)

		results = append(results, &SearchResult{
			Item:     &item,
			Rank:     rank,
			Headline: headline,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return results, total, nil
}
