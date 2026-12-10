package v1

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
	"github.com/prefeitura-rio/app-catalogo/internal/observability"
	"github.com/prefeitura-rio/app-catalogo/internal/services"
)

// searcher é o que o handler usa de services.SearchService.
type searcher interface {
	Search(ctx context.Context, req *models.SearchRequest) (*models.SearchResponse, error)
}

type SearchHandler struct {
	searchSvc  searcher
	citizenSvc *services.CitizenProfileService
}

func NewSearchHandler(searchSvc *services.SearchService, citizenSvc *services.CitizenProfileService) *SearchHandler {
	return &SearchHandler{searchSvc: searchSvc, citizenSvc: citizenSvc}
}

// Search godoc
// @Summary      Busca no catálogo
// @Description  Busca por serviços, cursos, vagas e oportunidades MEI. Suporta sintaxe websearch_to_tsquery: aspas para frase exata, - para exclusão, OR para alternativas.
// @Tags         busca
// @Produce      json
// @Param        q                  query  string    false  "Texto livre de busca"
// @Param        types              query  []string  false  "Tipos: service, course, job, mei_opportunity"  collectionFormat(multi)
// @Param        page               query  int       false  "Página (default: 1)"
// @Param        per_page           query  int       false  "Itens por página, máximo 100 (default: 10)"
// @Param        modalidade         query  string    false  "Modalidade: presencial, digital ou hibrido, sem diferenciar maiúsculas e acentos. Vale para os quatro tipos e traduz para o vocabulário de cada fonte: digital = serviço digital, curso Remoto, ONLINE ou LIVRE_FORMACAO_ONLINE e vaga Remoto; hibrido = serviço híbrido, curso Semipresencial ou HIBRIDO e vaga Híbrido; presencial = serviço presencial, curso Presencial ou PRESENCIAL e vaga Presencial (Semipresencial não é presencial). Outro valor (como remoto ou online) casa por substring com a modalidade gravada. O campo modalidade da resposta não muda"
// @Param        bairro             query  string    false  "Bairro do Rio de Janeiro"
// @Param        orgao              query  string    false  "Órgão ou secretaria responsável"
// @Param        gratuito           query  bool      false  "[course] true: só cursos gratuitos; false: só cursos pagos (custo informado pelo app-go-api). Só restringe cursos; curso sem o custo informado fica fora dos dois. Outro valor além de true e false → 400"
// @Param        turno              query  string    false  "[course] Turno: matutino, vespertino, noturno"
// @Param        regime_contratacao query  string    false  "[job] Regime: CLT, PJ, temporario"
// @Param        modelo_trabalho    query  string    false  "[job] Modelo: presencial, remoto, hibrido"
// @Param        pcd                query  bool      false  "[job] Apenas vagas exclusivas para PCD. Outro valor além de true e false → 400"
// @Param        faixa_salarial     query  string    false  "[job] Faixa salarial em salários mínimos (R$ 1.621): ate-2sm, 2-4sm, acima-4sm; outro valor → 400"
// @Param        canal_atendimento  query  string    false  "[service] Canal de atendimento habilitado do serviço: tipo (presencial, digital) ou subtipo do canal digital (telefone, whatsapp, e-mail, site), sem diferenciar maiúsculas e acentos; hibrido não é canal (use modalidade). Só restringe serviços"
// @Param        tema               query  string    false  "[service] Tema da Carta de Serviços: slug (saude, educacao, imoveis; o de /api/public/themes) ou nome do tema, sem diferenciar maiúsculas e acentos. Só restringe serviços"
// @Param        segmento           query  string    false  "[mei_opportunity] Segmento do negócio: o código CNAE da atividade da oportunidade (ex: 8130300). Só restringe oportunidades MEI"
// @Success      200                {object}  models.SearchResponse
// @Failure      400                {object}  map[string]string
// @Failure      500                {object}  map[string]string
// @Router       /api/v1/search [get]
// @Router       /api/public/search [get]
func (h *SearchHandler) Search(c *gin.Context) {
	req, err := parseSearchQuery(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	started := time.Now()
	// Rótulos com valores fixos (true|false): nunca o texto nem os tipos
	// enviados pelo cliente, para não explodir a cardinalidade da métrica.
	hasQuery := strconv.FormatBool(strings.TrimSpace(req.Q) != "")
	typeFilter := strconv.FormatBool(len(req.Types) > 0)
	defer func() {
		observability.SearchDuration.WithLabelValues(hasQuery, typeFilter).Observe(time.Since(started).Seconds())
	}()

	resp, err := h.searchSvc.Search(c.Request.Context(), &req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "falha na busca"})
		return
	}

	c.JSON(http.StatusOK, resp)
}

func parseSearchQuery(c *gin.Context) (models.SearchRequest, error) {
	types, err := models.ParseItemTypes(c.QueryArray("types"))
	if err != nil {
		return models.SearchRequest{}, err
	}
	faixaSalarial, err := models.ParseFaixaSalarial(c.Query("faixa_salarial"))
	if err != nil {
		return models.SearchRequest{}, err
	}
	gratuito, err := queryBool(c, "gratuito")
	if err != nil {
		return models.SearchRequest{}, err
	}
	pcd, err := queryBool(c, "pcd")
	if err != nil {
		return models.SearchRequest{}, err
	}
	req := models.SearchRequest{
		Types:   types,
		Q:       c.Query("q"),
		Page:    queryInt(c, "page", 1),
		PerPage: queryInt(c, "per_page", 10),
	}

	req.Filters = models.SearchFilters{
		Modalidade:        c.Query("modalidade"),
		Bairro:            c.Query("bairro"),
		Orgao:             c.Query("orgao"),
		Gratuito:          gratuito,
		Turno:             c.Query("turno"),
		RegimeContratacao: c.Query("regime_contratacao"),
		ModeloTrabalho:    c.Query("modelo_trabalho"),
		PCD:               pcd,
		FaixaSalarial:     faixaSalarial,
		CanalAtendimento:  c.Query("canal_atendimento"),
		Tema:              c.Query("tema"),
		Segmento:          c.Query("segmento"),
	}

	return req, nil
}

func queryInt(c *gin.Context, key string, def int) int {
	if v := c.Query(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// queryBool lê um parâmetro booleano do contrato. Ausente, vazio ou só espaços
// é "sem filtro" (nil); true e false (sem diferenciar caixa nem espaços nas
// pontas) viram o ponteiro do valor; qualquer outro valor é erro, como
// faixa_salarial, em vez de ser lido como false (gratuito=1 restringia aos
// cursos pagos). A mensagem cita o parâmetro e não ecoa o valor enviado.
func queryBool(c *gin.Context, key string) (*bool, error) {
	switch v := strings.ToLower(strings.TrimSpace(c.Query(key))); v {
	case "":
		return nil, nil
	case "true":
		b := true
		return &b, nil
	case "false":
		b := false
		return &b, nil
	default:
		return nil, fmt.Errorf("%s inválido: valores aceitos são true e false", key)
	}
}
