package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

const (
	maximumCartaServicosResponseBytes int64 = 8 << 20 // 8 MiB
	cartaRedirectBodyLimitBytes       int64 = 4 << 10 // 4 KiB
	cartaServicosDefaultPerPage             = 100
	cartaServicosMaxPerPage                 = 100
	// cartaHomeFeaturedListPerPage satisfaz page/per_page da API; home_featured não é paginado com data.
	cartaHomeFeaturedListPerPage = 1
	maxCartaServiceRedirectHops  = 3
	cartaServicosRetryAttempts   = 3
	cartaServicosRetryBaseDelay  = time.Second
)

// ErrServiceNotFound indica HTTP 404 na API CloudHub da Carta.
var ErrServiceNotFound = errors.New("carta-servicos: serviço não encontrado")

// CartaServicosClient consome a API MuleSoft CloudHub da Carta de Serviços.
type CartaServicosClient struct {
	baseURL    string
	httpClient *http.Client
}

func NewCartaServicosClient(baseURL string) (*CartaServicosClient, error) {
	normalized, err := normalizeCartaServicosBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	return &CartaServicosClient{
		baseURL:    normalized,
		httpClient: noRedirectHTTPClient(30 * time.Second),
	}, nil
}

func normalizeCartaServicosBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("carta-servicos: URL base inválida: %q", raw)
	}
	switch u.Scheme {
	case "https", "http":
	default:
		return "", fmt.Errorf("carta-servicos: scheme não permitido: %q", u.Scheme)
	}

	path := strings.TrimRight(u.Path, "/")
	switch {
	case path == "":
		u.Path = "/api"
	case path == "/api", strings.HasPrefix(path, "/api/"):
		u.Path = path
	default:
		u.Path = path + "/api"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// --- DTOs -------------------------------------------------------------------

type CartaMeta struct {
	Page       int `json:"page"`
	PerPage    int `json:"per_page"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

type CartaTheme struct {
	Slug              string `json:"slug"`
	Name              string `json:"name"`
	SubthemesCount    int    `json:"subthemesCount"`
	PublishedServices int    `json:"publishedServices"`
}

// CartaHomeFeatured é o DTO CloudHub/local do destaque editorial (tipo canônico em models).
type CartaHomeFeatured = models.CartaHomeFeatured

type CartaSubtheme struct {
	Slug              string `json:"slug"`
	Name              string `json:"name"`
	PublishedServices int    `json:"publishedServices"`
}

// CartaServiceListItem é o item retornado por GET /subthemes/{slug}/services.
type CartaServiceListItem struct {
	Slug                        string  `json:"slug"`
	Name                        string  `json:"name"`
	ServiceCatalogID            string  `json:"serviceCatalogId"`
	ArticleID                   string  `json:"articleId"`
	ArticleVersion              int     `json:"articleVersion"`
	ArticleStatus               string  `json:"articleStatus"`
	CreatedDate                 string  `json:"createdDate"`
	LastModifiedDate            string  `json:"lastModifiedDate"`
	LastPublishedDate           string  `json:"lastPublishedDate"`
	ResponsibleOrgUnit          string  `json:"responsibleOrgUnit"`
	ResponsibleOrgUnitShortName string  `json:"responsibleOrgUnitShortName"`
	ResponsibleOrgUnitSiciCode  *string `json:"responsibleOrgUnitSiciCode"`
	Summary                     string  `json:"summary"`
	ServiceDeadline             *string `json:"serviceDeadline"`
	// Cost é "Gratuito" ou "Pago" (o valor "A combinar" foi descontinuado).
	Cost      *string  `json:"cost"`
	CostValue *float64 `json:"costValue"`
	// CostValueText é o valor do custo em texto livre (ex.: "Pagamento de DARM");
	// CostValue é null quando este campo está preenchido.
	// É texto puro (até 255 caracteres, sem HTML): quem consome deve escapá-lo ao renderizar.
	CostValueText *string `json:"costValueText"`
	// IsFree é derivado de Cost no Salesforce (Gratuito => true).
	IsFree                bool `json:"isFree"`
	FixarDestaque         bool `json:"fixarDestaque"`
	AllowTicketSubmission bool `json:"allowTicketSubmission"`
	AllowsAnonymity       bool `json:"allowsAnonymity"`
}

// EffectiveModifiedAt retorna o maior timestamp entre lastModified e lastPublished.
func (s CartaServiceListItem) EffectiveModifiedAt() time.Time {
	return maxTime(parseCartaTime(s.LastModifiedDate), parseCartaTime(s.LastPublishedDate))
}

type CartaServiceDetail struct {
	Slug                        string             `json:"slug"`
	Name                        string             `json:"name"`
	ServiceCatalogID            string             `json:"serviceCatalogId"`
	ArticleID                   string             `json:"articleId"`
	ArticleVersion              int                `json:"articleVersion"`
	ArticleStatus               string             `json:"articleStatus"`
	CreatedDate                 string             `json:"createdDate"`
	LastModifiedDate            string             `json:"lastModifiedDate"`
	LastPublishedDate           string             `json:"lastPublishedDate"`
	SlugHistory                 []string           `json:"slugHistory"`
	ThemeSlug                   string             `json:"themeSlug"`
	ThemeName                   string             `json:"themeName"`
	SubthemeSlug                string             `json:"subthemeSlug"`
	SubthemeName                string             `json:"subthemeName"`
	ResponsibleOrgUnit          string             `json:"responsibleOrgUnit"`
	ResponsibleOrgUnitShortName string             `json:"responsibleOrgUnitShortName"`
	ResponsibleOrgUnitSiciCode  *string            `json:"responsibleOrgUnitSiciCode"`
	Flags                       CartaServiceFlags  `json:"flags"`
	Info                        CartaServiceInfo   `json:"info"`
	HowToRequest                CartaHowToRequest  `json:"howToRequest"`
	Channels                    []CartaChannel     `json:"channels"`
	Buttons                     []CartaButton      `json:"buttons"`
	Legislation                 []CartaLegislation `json:"legislation"`
	ServicePoints               []json.RawMessage  `json:"servicePoints" swaggertype:"array,object"`
}

type CartaServiceFlags struct {
	AllowsAnonymity        bool   `json:"allowsAnonymity"`
	AllowTicketSubmission  bool   `json:"allowTicketSubmission"`
	ActiveCategoryConfigID string `json:"activeCategoryConfigId,omitempty"`
	ActiveCategoryName     string `json:"activeCategoryName,omitempty"`
}

type CartaServiceInfo struct {
	Summary         string   `json:"summary"`
	FullDescription string   `json:"fullDescription"`
	TargetAudience  []string `json:"targetAudience"`
	// Cost é "Gratuito" ou "Pago" (o valor "A combinar" foi descontinuado).
	Cost      *string  `json:"cost"`
	CostValue *float64 `json:"costValue"`
	// CostValueText é o valor do custo em texto livre (ex.: "Pagamento de DARM");
	// CostValue é null quando este campo está preenchido.
	// É texto puro (até 255 caracteres, sem HTML): quem consome deve escapá-lo ao renderizar.
	CostValueText *string `json:"costValueText"`
	// IsFree é derivado de Cost no Salesforce (Gratuito => true).
	IsFree          bool    `json:"isFree"`
	ServiceDeadline *string `json:"serviceDeadline"`
}

type CartaHowToRequest struct {
	Instructions  string   `json:"instructions"`
	ServiceResult string   `json:"serviceResult"`
	RequiredDocs  []string `json:"requiredDocs"`
	Exclusions    *string  `json:"exclusions"`
}

type CartaChannel struct {
	Order        int    `json:"order"`
	Type         string `json:"type"`
	Endereco     string `json:"endereco,omitempty"`
	Titulo       string `json:"titulo,omitempty"`
	MapURL       string `json:"mapUrl,omitempty"`
	Value        string `json:"value,omitempty"`
	ChannelType  string `json:"channelType,omitempty"`
	WhatsappLink string `json:"whatsappLink,omitempty"`
	Enabled      bool   `json:"enabled"`
}

type CartaButton struct {
	Order       int    `json:"order"`
	Title       string `json:"title"`
	Description string `json:"description"`
	URL         string `json:"url"`
	Enabled     bool   `json:"enabled"`
}

type CartaLegislation struct {
	Order  int    `json:"order"`
	Titulo string `json:"titulo"`
}

// ServiceRedirectError indica que o slug solicitado foi movido (301).
type ServiceRedirectError struct {
	FromSlug string
	ToSlug   string
}

func (e *ServiceRedirectError) Error() string {
	return fmt.Sprintf("carta-servicos: slug %q redireciona para %q", e.FromSlug, e.ToSlug)
}

// --- Endpoints --------------------------------------------------------------

type cartaPagedResponse[T any] struct {
	Meta CartaMeta `json:"meta"`
	Data []T       `json:"data"`
}

type cartaThemesFeaturedResponse struct {
	Meta         CartaMeta           `json:"meta"`
	Data         []CartaTheme        `json:"data"`
	HomeFeatured []CartaHomeFeatured `json:"home_featured"`
}

type cartaServiceDetailResponse struct {
	Data CartaServiceDetail `json:"data"`
}

type cartaRedirectBody struct {
	Redirect string `json:"redirect"`
}

// ListThemes retorna uma página de temas.
func (c *CartaServicosClient) ListThemes(ctx context.Context, page, perPage int, includeEmpty bool) ([]CartaTheme, CartaMeta, error) {
	q := url.Values{}
	q.Set("page", strconv.Itoa(page))
	q.Set("per_page", strconv.Itoa(clampPerPage(perPage)))
	if includeEmpty {
		q.Set("include_empty", "true")
	}
	var resp cartaPagedResponse[CartaTheme]
	if err := c.getJSON(ctx, "/themes", q, &resp); err != nil {
		return nil, CartaMeta{}, err
	}
	return resp.Data, resp.Meta, nil
}

// ListHomeFeatured retorna a lista editorial da home (não paginada junto com data).
func (c *CartaServicosClient) ListHomeFeatured(ctx context.Context) ([]CartaHomeFeatured, error) {
	q := url.Values{}
	q.Set("page", "1")
	q.Set("per_page", strconv.Itoa(cartaHomeFeaturedListPerPage))
	q.Set("include_featured", "true")
	var resp cartaThemesFeaturedResponse
	if err := c.getJSON(ctx, "/themes", q, &resp); err != nil {
		return nil, err
	}
	if resp.HomeFeatured == nil {
		return []CartaHomeFeatured{}, nil
	}
	return resp.HomeFeatured, nil
}

// ListAllThemes pagina todos os temas.
func (c *CartaServicosClient) ListAllThemes(ctx context.Context, includeEmpty bool) ([]CartaTheme, error) {
	var all []CartaTheme
	page := 1
	for {
		items, meta, err := c.ListThemes(ctx, page, cartaServicosDefaultPerPage, includeEmpty)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if page >= meta.TotalPages || len(items) == 0 {
			break
		}
		page++
	}
	return all, nil
}

// ListSubthemes retorna uma página de subtemas de um tema.
func (c *CartaServicosClient) ListSubthemes(ctx context.Context, themeSlug string, page, perPage int) ([]CartaSubtheme, CartaMeta, error) {
	themeSlug = strings.TrimSpace(themeSlug)
	if themeSlug == "" {
		return nil, CartaMeta{}, fmt.Errorf("carta-servicos: theme slug vazio")
	}
	q := url.Values{}
	q.Set("page", strconv.Itoa(page))
	q.Set("per_page", strconv.Itoa(clampPerPage(perPage)))
	var resp cartaPagedResponse[CartaSubtheme]
	if err := c.getJSON(ctx, "/themes/"+url.PathEscape(themeSlug)+"/subthemes", q, &resp); err != nil {
		return nil, CartaMeta{}, err
	}
	return resp.Data, resp.Meta, nil
}

// ListAllSubthemes pagina todos os subtemas de um tema.
// Falha se o meta indicar itens mas a página vier vazia, ou se o total coletado
// for menor que meta.total — evita soft-delete/hierarquia incompleta sob respostas truncadas.
func (c *CartaServicosClient) ListAllSubthemes(ctx context.Context, themeSlug string) ([]CartaSubtheme, error) {
	var all []CartaSubtheme
	expectedTotal := -1
	page := 1
	for {
		items, meta, err := c.ListSubthemes(ctx, themeSlug, page, cartaServicosDefaultPerPage)
		if err != nil {
			return nil, err
		}
		if page == 1 {
			expectedTotal = meta.Total
		}
		if meta.Total > 0 && len(items) == 0 {
			return nil, fmt.Errorf(
				"carta-servicos: tema %q: meta.total=%d mas data vazia (page=%d)",
				themeSlug, meta.Total, page,
			)
		}
		all = append(all, items...)
		if page >= meta.TotalPages || len(items) == 0 {
			break
		}
		page++
	}
	if expectedTotal > 0 && len(all) < expectedTotal {
		return nil, fmt.Errorf(
			"carta-servicos: tema %q: esperava %d subtemas, obteve %d",
			themeSlug, expectedTotal, len(all),
		)
	}
	return all, nil
}

// ListServicesBySubtheme retorna uma página de serviços de um subtema.
func (c *CartaServicosClient) ListServicesBySubtheme(ctx context.Context, subthemeSlug string, page, perPage int) ([]CartaServiceListItem, CartaMeta, error) {
	subthemeSlug = strings.TrimSpace(subthemeSlug)
	if subthemeSlug == "" {
		return nil, CartaMeta{}, fmt.Errorf("carta-servicos: subtheme slug vazio")
	}
	q := url.Values{}
	q.Set("page", strconv.Itoa(page))
	q.Set("per_page", strconv.Itoa(clampPerPage(perPage)))
	var resp cartaPagedResponse[CartaServiceListItem]
	if err := c.getJSON(ctx, "/subthemes/"+url.PathEscape(subthemeSlug)+"/services", q, &resp); err != nil {
		return nil, CartaMeta{}, err
	}
	return resp.Data, resp.Meta, nil
}

// ListAllServicesBySubtheme pagina todos os serviços de um subtema.
func (c *CartaServicosClient) ListAllServicesBySubtheme(ctx context.Context, subthemeSlug string) ([]CartaServiceListItem, error) {
	var all []CartaServiceListItem
	page := 1
	for {
		items, meta, err := c.ListServicesBySubtheme(ctx, subthemeSlug, page, cartaServicosDefaultPerPage)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if page >= meta.TotalPages || len(items) == 0 {
			break
		}
		page++
	}
	return all, nil
}

// GetService retorna o detalhe de um serviço pelo slug.
// Em caso de 301, retorna *ServiceRedirectError com o slug de destino.
func (c *CartaServicosClient) GetService(ctx context.Context, slug string) (*CartaServiceDetail, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return nil, fmt.Errorf("carta-servicos: service slug vazio")
	}

	reqURL := c.baseURL + "/services/" + url.PathEscape(slug)

	var lastErr error
	for attempt := range cartaServicosRetryAttempts {
		if attempt > 0 {
			delay := cartaServicosRetryBaseDelay * (1 << (attempt - 1))
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("carta-servicos: request: %w", ctx.Err())
			case <-time.After(delay):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, fmt.Errorf("carta-servicos: criar request: %w", err)
		}
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("carta-servicos: request: %w", err)
			continue
		}

		switch resp.StatusCode {
		case http.StatusOK:
			body, err := readBoundedHTTPBody(resp.Body, maximumCartaServicosResponseBytes)
			_ = resp.Body.Close()
			if err != nil {
				return nil, fmt.Errorf("carta-servicos: ler resposta: %w", err)
			}
			var wrapper cartaServiceDetailResponse
			if err := json.Unmarshal(body, &wrapper); err != nil {
				return nil, fmt.Errorf("carta-servicos: decodificar detalhe: %w", err)
			}
			if wrapper.Data.Slug == "" {
				return nil, fmt.Errorf("carta-servicos: detalhe sem slug")
			}
			return &wrapper.Data, nil

		case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			body, err := readBoundedHTTPBody(resp.Body, cartaRedirectBodyLimitBytes)
			_ = resp.Body.Close()
			if err != nil {
				return nil, fmt.Errorf("carta-servicos: ler redirect: %w", err)
			}
			toSlug := extractRedirectSlug(resp.Header.Get("Location"), body)
			if toSlug == "" {
				return nil, fmt.Errorf("carta-servicos: redirect sem slug de destino (status %d)", resp.StatusCode)
			}
			return nil, &ServiceRedirectError{FromSlug: slug, ToSlug: toSlug}

		case http.StatusNotFound:
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, cartaRedirectBodyLimitBytes))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: %s", ErrServiceNotFound, slug)

		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, cartaRedirectBodyLimitBytes))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("carta-servicos: GET /services/%s status %d", slug, resp.StatusCode)
		}
	}
	return nil, lastErr
}

// GetServiceCanonical resolve redirects (até maxCartaServiceRedirectHops) e retorna o detalhe canônico.
func (c *CartaServicosClient) GetServiceCanonical(ctx context.Context, slug string) (*CartaServiceDetail, string, error) {
	seen := make(map[string]struct{}, maxCartaServiceRedirectHops)
	current := strings.TrimSpace(slug)
	for hop := 0; hop < maxCartaServiceRedirectHops; hop++ {
		if current == "" {
			return nil, "", fmt.Errorf("carta-servicos: service slug vazio")
		}
		if _, dup := seen[current]; dup {
			return nil, "", fmt.Errorf("carta-servicos: ciclo de redirect em %q", slug)
		}
		seen[current] = struct{}{}

		detail, err := c.GetService(ctx, current)
		if err == nil {
			return detail, detail.Slug, nil
		}
		var redir *ServiceRedirectError
		if !errors.As(err, &redir) {
			return nil, "", err
		}
		current = strings.TrimSpace(redir.ToSlug)
	}
	return nil, "", fmt.Errorf("carta-servicos: muitos redirects para %q", slug)
}

func extractRedirectSlug(location string, body []byte) string {
	var redirectBody cartaRedirectBody
	if len(body) > 0 {
		_ = json.Unmarshal(body, &redirectBody)
		if slug := strings.TrimSpace(redirectBody.Redirect); slug != "" {
			return strings.Trim(slug, "/")
		}
	}
	location = strings.TrimSpace(location)
	if location == "" {
		return ""
	}
	// Location pode ser path relativo: /api/services/novo-slug
	if u, err := url.Parse(location); err == nil {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 1 {
			return parts[len(parts)-1]
		}
	}
	return ""
}

func (c *CartaServicosClient) getJSON(ctx context.Context, path string, query url.Values, dest any) error {
	reqURL := c.baseURL + path
	if len(query) > 0 {
		reqURL += "?" + query.Encode()
	}

	var lastErr error
	for attempt := range cartaServicosRetryAttempts {
		if attempt > 0 {
			delay := cartaServicosRetryBaseDelay * (1 << (attempt - 1))
			select {
			case <-ctx.Done():
				return fmt.Errorf("carta-servicos: request: %w", ctx.Err())
			case <-time.After(delay):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return fmt.Errorf("carta-servicos: criar request: %w", err)
		}
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("carta-servicos: request: %w", err)
			continue
		}

		body, err := readBoundedHTTPBody(resp.Body, maximumCartaServicosResponseBytes)
		_ = resp.Body.Close()
		if err != nil {
			return fmt.Errorf("carta-servicos: ler resposta: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("carta-servicos: %s status %d", path, resp.StatusCode)
		}
		if err := json.Unmarshal(body, dest); err != nil {
			return fmt.Errorf("carta-servicos: decodificar %s: %w", path, err)
		}
		return nil
	}
	return lastErr
}

func clampPerPage(perPage int) int {
	if perPage <= 0 {
		return cartaServicosDefaultPerPage
	}
	if perPage > cartaServicosMaxPerPage {
		return cartaServicosMaxPerPage
	}
	return perPage
}

func parseCartaTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.000Z",
		"2006-01-02T15:04:05Z",
	}
	for _, f := range formats {
		if t, err := time.Parse(f, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
