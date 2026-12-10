package v1

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prefeitura-rio/app-catalogo/internal/api/openapicheck"
	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

// home_featured sai com autoserviceCategory null quando o destaque não tem
// categoria (campo sempre presente no JSON). O contrato 3.1 precisa aceitar o
// null e a string.
func TestCartaHandler_ListThemesWithFeatured_ValidaNoOpenAPI31(t *testing.T) {
	doc := openapicheck.Load(t, "../../../../openapi.yaml")
	categoria := "Digital"

	cases := map[string][]models.CartaHomeFeatured{
		"categoria nula":          {{Slug: "iptu-2026", Name: "IPTU 2026", Position: 1, ThemeSlug: "tributos"}},
		"categoria preenchida":    {{Slug: "iptu-2026", Name: "IPTU 2026", Position: 1, AutoserviceCategory: &categoria}},
		"destaques mistos":        {{Slug: "a", Name: "A", Position: 1, AutoserviceCategory: &categoria}, {Slug: "b", Name: "B", Position: 2}},
		"curadoria sem destaques": {},
	}
	for name, featured := range cases {
		t.Run(name, func(t *testing.T) {
			store := &stubCartaStore{
				themes:       []models.CartaTheme{{Slug: "tributos", Name: "Tributos", PublishedServices: 3}},
				themeMeta:    models.CartaMeta{Page: 1, PerPage: 100, Total: 1, TotalPages: 1},
				homeFeatured: featured,
			}
			w := httptest.NewRecorder()
			setupCartaRouter(newCartaHandler(store)).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/public/themes?per_page=100&include_featured=true", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			doc.ValidateResponse(t, http.MethodGet, "/api/public/themes", "200", w.Body.Bytes())
		})
	}
}
