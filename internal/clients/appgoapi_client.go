package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const maximumAppGoAPIResponseBytes int64 = 1 << 20 // ~1MiB

// AppGoAPIClient consome a API pública do app-go-api.
type AppGoAPIClient struct {
	baseURL      string
	tokenManager *KeycloakTokenManager
	httpClient   *http.Client
	resilience   *resilientCaller
}

func NewAppGoAPIClient(baseURL string, tokenManager *KeycloakTokenManager) *AppGoAPIClient {
	return &AppGoAPIClient{
		baseURL:      baseURL,
		tokenManager: tokenManager,
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		resilience:   newResilientCaller("appgoapi", defaultAppGoAPIResilience),
	}
}

// CircuitState retorna o estado atual do circuit breaker do cliente.
func (c *AppGoAPIClient) CircuitState() CircuitState {
	return c.resilience.breaker.State()
}

// flexString aceita string ou número JSON.
// Números são convertidos para sua representação em string (ex: 81 → "81").
// Outros tipos (objeto, null) resultam em string vazia.
type flexString string

func (s *flexString) UnmarshalJSON(b []byte) error {
	// Tenta string primeiro
	var str string
	if err := json.Unmarshal(b, &str); err == nil {
		*s = flexString(str)
		return nil
	}
	// Tenta número e converte para string (IDs inteiros da API)
	var n json.Number
	if err := json.Unmarshal(b, &n); err == nil {
		*s = flexString(n.String())
		return nil
	}
	*s = ""
	return nil
}

// CourseCategoria representa uma categoria de curso.
type CourseCategoria struct {
	ID   int    `json:"id"`
	Nome string `json:"nome"`
}

// CourseLocation é um local de realização do curso (models.LocationClass no app-go-api).
// O sync lê só o bairro, que vira catalog_items.bairros (DEV-1096).
type CourseLocation struct {
	Neighborhood string `json:"neighborhood"`
}

// Course representa um curso do app-go-api.
// Estrutura real: GET /api/public/courses → {"data": {"courses": [...], "pagination": {...}}}
//
// Gratuito diz se o curso é gratuito (true) ou pago (false); o app-go-api sempre
// o informa. É ponteiro para que a resposta sem o campo (fonte antiga) fique
// desconhecida (nil) e nunca vire "pago": o sync grava o valor no source_data e
// o filtro gratuito da busca lê dele (DEV-1095).
//
// Locations são os locais onde o curso presencial ocorre; curso remoto não tem
// nenhum. O sync grava os bairros deles em bairros (DEV-1096). O OpenAPI do
// app-go-api não declara o campo em models.Curso, mas a resposta o traz.
type Course struct {
	ID              flexString        `json:"id"`
	Title           string            `json:"title"`
	Description     string            `json:"description"`
	TargetAudience  string            `json:"target_audience"`
	Organization    string            `json:"organization"`
	Modalidade      string            `json:"modalidade"`
	Turno           string            `json:"turno"`
	Theme           string            `json:"theme"`
	Categorias      []CourseCategoria `json:"categorias"`
	Locations       []CourseLocation  `json:"locations,omitempty"`
	URL             string            `json:"link_inscricao"`
	ImageURL        string            `json:"cover_image"`
	CargaHoraria    int               `json:"carga_horaria"`
	HasCertificate  bool              `json:"has_certificate"`
	Gratuito        *bool             `json:"gratuito"`
	IsVisible       bool              `json:"is_visible"`
	Status          string            `json:"status"` // "published","approved","opened","canceled","draft"
	DataLimiteInscr *time.Time        `json:"data_limite_inscricoes"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

type coursesPageResponse struct {
	Data struct {
		Courses    []Course `json:"courses"`
		Pagination struct {
			Total int `json:"total"`
			Page  int `json:"page"`
		} `json:"pagination"`
	} `json:"data"`
}

// Job representa uma vaga de emprego do app-go-api.
// Estrutura real: GET /api/public/empregabilidade/vagas → {"data": [...], "meta": {"total": N, ...}}
type Job struct {
	ID                string  `json:"id"`
	Title             string  `json:"titulo"`
	Description       string  `json:"descricao"`
	ValorVaga         float64 `json:"valor_vaga"`
	Bairro            string  `json:"bairro"`
	AcessibilidadePCD string  `json:"acessibilidade_pcd"`
	Status            string  `json:"status"` // publicado_ativo, vaga_congelada, vaga_descontinuada, …
	Contratante       struct {
		NomeFantasia string `json:"nome_fantasia"`
		URLLogo      string `json:"url_logo"`
	} `json:"contratante"`
	RegimeContratacao struct {
		Descricao string `json:"descricao"`
	} `json:"regime_contratacao"`
	ModeloTrabalho struct {
		Descricao string `json:"descricao"`
	} `json:"modelo_trabalho"`
	OrgaoParceiro *struct {
		Name  string `json:"name"`
		Sigla string `json:"sigla"`
	} `json:"orgao_parceiro"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MEIOpportunity representa uma oportunidade MEI.
// Estrutura real: GET /api/public/oportunidades-mei → {"data": [...], "meta": {"total": N, ...}}
type MEIOpportunity struct {
	ID                flexString `json:"id"`
	Title             string     `json:"titulo"`
	Description       string     `json:"descricao_servico"`
	OutrasInformacoes string     `json:"outras_informacoes"`
	OrgaoID           string     `json:"orgao_id"`
	CNAEIDs           []string   `json:"cnae_ids"`
	Logradouro        string     `json:"logradouro"`
	Numero            string     `json:"numero"`
	Bairro            string     `json:"bairro"`
	Cidade            string     `json:"cidade"`
	FormaPagamento    string     `json:"forma_pagamento"`
	PrazoPagamento    string     `json:"prazo_pagamento"`
	DataExpiracao     *time.Time `json:"data_expiracao"`
	ImageURL          string     `json:"cover_image"`
	Status            string     `json:"status"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

type meiPageResponse struct {
	Data []MEIOpportunity `json:"data"`
	Meta struct {
		Total    int `json:"total"`
		Page     int `json:"page"`
		PageSize int `json:"page_size"`
	} `json:"meta"`
}

type jobsPageResponse struct {
	Data []Job `json:"data"`
	Meta struct {
		Total    int `json:"total"`
		Page     int `json:"page"`
		PageSize int `json:"page_size"`
	} `json:"meta"`
}

func (c *AppGoAPIClient) doGet(ctx context.Context, path string, dest interface{}) error {
	authHeader, err := c.tokenManager.BearerToken(ctx)
	if err != nil {
		return fmt.Errorf("appgoapi: falha ao obter token: %w", err)
	}

	return c.resilience.do(ctx, func(attemptCtx context.Context) error {
		return c.getOnce(attemptCtx, path, authHeader, dest)
	})
}

// getOnce faz uma tentativa de GET no app-go-api. Falhas que valem repetir
// (transporte, timeout, 5xx, 429) voltam marcadas como transitórias.
func (c *AppGoAPIClient) getOnce(ctx context.Context, path, authHeader string, dest interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("appgoapi: falha ao criar request: %w", err)
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return markTransient(fmt.Errorf("appgoapi: falha na requisição: %w", err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := readBoundedHTTPBody(resp.Body, maximumAppGoAPIResponseBytes)
	if err != nil {
		readErr := fmt.Errorf("appgoapi: falha ao ler resposta: %w", err)
		if errors.Is(err, errHTTPBodyTooLarge) {
			return readErr
		}
		return markTransient(readErr)
	}
	if resp.StatusCode != http.StatusOK {
		statusErr := fmt.Errorf("appgoapi: retornou status %d", resp.StatusCode)
		if isTransientStatus(resp.StatusCode) {
			return markTransient(statusErr)
		}
		return statusErr
	}

	if err := json.Unmarshal(body, dest); err != nil {
		return fmt.Errorf("appgoapi: resposta JSON inválida: %w", err)
	}
	return nil
}

// GetCourses retorna cursos paginados.
func (c *AppGoAPIClient) GetCourses(ctx context.Context, page int, updatedSince time.Time) ([]Course, int, error) {
	// app-go-api ListPublic usa "limit" (não per_page); default remoto é 10.
	path := fmt.Sprintf("/api/public/courses?page=%d&limit=100", page)
	if !updatedSince.IsZero() {
		path += "&updated_since=" + updatedSince.UTC().Format(time.RFC3339)
	}

	var resp coursesPageResponse
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, 0, err
	}
	return resp.Data.Courses, resp.Data.Pagination.Total, nil
}

// GetJobs retorna vagas de emprego paginadas.
func (c *AppGoAPIClient) GetJobs(ctx context.Context, page int, updatedSince time.Time) ([]Job, int, error) {
	// app-go-api PublicList usa "pageSize" (não per_page); default remoto é 10.
	// Filtra apenas publicadas ativas — congeladas/descontinuadas saem via SoftDeleteActiveNotIn.
	path := fmt.Sprintf("/api/public/empregabilidade/vagas?page=%d&pageSize=100&status=publicado_ativo", page)
	if !updatedSince.IsZero() {
		path += "&updated_since=" + updatedSince.UTC().Format(time.RFC3339)
	}

	var resp jobsPageResponse
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, 0, err
	}
	return resp.Data, resp.Meta.Total, nil
}

// GetMEIOpportunities retorna oportunidades MEI paginadas.
func (c *AppGoAPIClient) GetMEIOpportunities(ctx context.Context, page int, updatedSince time.Time) ([]MEIOpportunity, int, error) {
	// app-go-api List usa "pageSize" (não per_page); default remoto é 10.
	path := fmt.Sprintf("/api/public/oportunidades-mei?page=%d&pageSize=100&status=active", page)
	if !updatedSince.IsZero() {
		path += "&updated_since=" + updatedSince.UTC().Format(time.RFC3339)
	}

	var resp meiPageResponse
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, 0, err
	}
	return resp.Data, resp.Meta.Total, nil
}
