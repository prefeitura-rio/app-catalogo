package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prefeitura-rio/app-catalogo/internal/clients"
	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

// --- stubs ------------------------------------------------------------------

type stubCartaClient struct {
	themes          []clients.CartaTheme
	subthemes       map[string][]clients.CartaSubtheme
	services        map[string][]clients.CartaServiceListItem
	details         map[string]*clients.CartaServiceDetail
	redirects       map[string]string
	homeFeatured    []models.CartaHomeFeatured
	homeFeaturedErr error
	listErr         error
	detailErr       error
	getCalls        []string
	mu              sync.Mutex
}

func (s *stubCartaClient) ListAllThemes(ctx context.Context, includeEmpty bool) ([]clients.CartaTheme, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.themes, nil
}

func (s *stubCartaClient) ListHomeFeatured(ctx context.Context) ([]models.CartaHomeFeatured, error) {
	if s.homeFeaturedErr != nil {
		return nil, s.homeFeaturedErr
	}
	if s.homeFeatured == nil {
		return []models.CartaHomeFeatured{}, nil
	}
	return s.homeFeatured, nil
}

func (s *stubCartaClient) ListAllSubthemes(ctx context.Context, themeSlug string) ([]clients.CartaSubtheme, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.subthemes[themeSlug], nil
}

func (s *stubCartaClient) ListAllServicesBySubtheme(ctx context.Context, subthemeSlug string) ([]clients.CartaServiceListItem, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.services[subthemeSlug], nil
}

func (s *stubCartaClient) GetService(ctx context.Context, slug string) (*clients.CartaServiceDetail, error) {
	s.mu.Lock()
	s.getCalls = append(s.getCalls, slug)
	s.mu.Unlock()

	if s.detailErr != nil {
		return nil, s.detailErr
	}
	if to, ok := s.redirects[slug]; ok {
		return nil, &clients.ServiceRedirectError{FromSlug: slug, ToSlug: to}
	}
	d, ok := s.details[slug]
	if !ok {
		return nil, fmt.Errorf("%w: %s", clients.ErrServiceNotFound, slug)
	}
	return d, nil
}

func (s *stubCartaClient) GetServiceCanonical(ctx context.Context, slug string) (*clients.CartaServiceDetail, string, error) {
	seen := map[string]struct{}{}
	current := slug
	for hop := 0; hop < 3; hop++ {
		if _, dup := seen[current]; dup {
			return nil, "", fmt.Errorf("redirect cycle")
		}
		seen[current] = struct{}{}
		d, err := s.GetService(ctx, current)
		if err == nil {
			return d, d.Slug, nil
		}
		var redir *clients.ServiceRedirectError
		if !errors.As(err, &redir) {
			return nil, "", err
		}
		current = redir.ToSlug
	}
	return nil, "", fmt.Errorf("muitos redirects")
}

type stubSyncRepo struct {
	mu            sync.Mutex
	cursor        *models.SalesForceSyncCursor
	cursorErr     error
	upserted      []*models.CatalogItem
	upsertErr     error
	softDeleted   []string
	softDeleteErr error
	orphanKept    []string
	orphanCount   int64
	orphanErr     error
	events        []*models.SyncEvent
	eventUpdates  []models.SyncEventStatus
	recordErr     error
	updateIDs     []int64
	updateCtxErrs []error
}

func (r *stubSyncRepo) RecordSyncEvent(ctx context.Context, event *models.SyncEvent) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	if r.recordErr != nil {
		return 0, r.recordErr
	}
	return int64(len(r.events)), nil
}

func (r *stubSyncRepo) UpdateSyncEvent(ctx context.Context, id int64, status models.SyncEventStatus, processed, failed int, errMsg string, durationMs int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.eventUpdates = append(r.eventUpdates, status)
	r.updateIDs = append(r.updateIDs, id)
	r.updateCtxErrs = append(r.updateCtxErrs, ctx.Err())
	return nil
}

func (r *stubSyncRepo) GetSalesForceCursor(ctx context.Context, objectType string) (*models.SalesForceSyncCursor, error) {
	if r.cursorErr != nil {
		return nil, r.cursorErr
	}
	if r.cursor == nil {
		return nil, nil
	}
	return r.cursor, nil
}

func (r *stubSyncRepo) UpsertSalesForceCursor(ctx context.Context, objectType string, lastSyncAt time.Time, deltaToken string, lastFullAt *time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lastFullAt == nil && r.cursor != nil {
		lastFullAt = r.cursor.LastFullAt // como o COALESCE do repositório
	}
	r.cursor = &models.SalesForceSyncCursor{ObjectType: objectType, LastSyncAt: &lastSyncAt, LastDeltaToken: deltaToken, LastFullAt: lastFullAt}
	return nil
}

func (r *stubSyncRepo) Upsert(ctx context.Context, item *models.CatalogItem) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.upsertErr != nil {
		return r.upsertErr
	}
	r.upserted = append(r.upserted, item)
	return nil
}

func (r *stubSyncRepo) UpsertBatch(ctx context.Context, items []*models.CatalogItem) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.upsertErr != nil {
		return 0, r.upsertErr
	}
	r.upserted = append(r.upserted, items...)
	return len(items), nil
}

func (r *stubSyncRepo) SoftDelete(ctx context.Context, source models.ItemSource, externalID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.softDeleteErr != nil {
		return r.softDeleteErr
	}
	r.softDeleted = append(r.softDeleted, externalID)
	return nil
}

func (r *stubSyncRepo) SoftDeleteActiveNotIn(ctx context.Context, source models.ItemSource, keepExternalIDs []string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.orphanErr != nil {
		return 0, r.orphanErr
	}
	r.orphanKept = append([]string{}, keepExternalIDs...)
	return r.orphanCount, nil
}

func sampleDetail(slug, name string) *clients.CartaServiceDetail {
	cost := "Gratuito"
	return &clients.CartaServiceDetail{
		Slug:                        slug,
		Name:                        name,
		ArticleStatus:               "Online",
		LastModifiedDate:            "2026-08-20T04:56:30.000Z",
		LastPublishedDate:           "2026-08-14T23:40:16.000Z",
		ThemeSlug:                   "tributos",
		ThemeName:                   "Tributos",
		SubthemeSlug:                "iptu",
		SubthemeName:                "IPTU",
		ResponsibleOrgUnit:          "SMFP",
		ResponsibleOrgUnitShortName: "SMFP",
		Info: clients.CartaServiceInfo{
			Summary:         "<p>Resumo do serviço</p>",
			FullDescription: "<h2>O que é</h2><p>Descrição completa</p>",
			TargetAudience:  []string{"Publico_em_geral"},
			Cost:            &cost,
			IsFree:          true,
		},
		HowToRequest: clients.CartaHowToRequest{
			Instructions: "<p>Instruções</p>",
			RequiredDocs: []string{"RG", "CPF"},
		},
		Channels: []clients.CartaChannel{
			{Type: "Digital", Enabled: true},
			{Type: "Presencial", Enabled: true},
		},
		Buttons: []clients.CartaButton{
			{Title: "Acessar", URL: "https://example.com/svc", Enabled: true},
		},
	}
}

func sampleListItem(slug string, modified string) clients.CartaServiceListItem {
	return clients.CartaServiceListItem{
		Slug:             slug,
		Name:             slug,
		ArticleStatus:    "Online",
		LastModifiedDate: modified,
	}
}

type stubHierarchyRepo struct {
	mu                   sync.Mutex
	themes               []*models.CartaTheme
	subthemes            []*models.CartaSubtheme
	aliases              map[string]string
	themeKeep            []string
	subthemeKeeps        map[string][]string
	propagated           []models.CartaHierarchyLabel
	propagateCalls       int
	homeFeatured         []models.CartaHomeFeatured
	replaceFeaturedCalls int
	refreshCalls         int
	upsertThemeErr       error
	upsertSubErr         error
	softThemeErr         error
	softSubErr           error
	propagateErr         error
	refreshErr           error
	replaceFeaturedErr   error
}

func (h *stubHierarchyRepo) UpsertTheme(ctx context.Context, theme *models.CartaTheme) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.upsertThemeErr != nil {
		return h.upsertThemeErr
	}
	cp := *theme
	h.themes = append(h.themes, &cp)
	return nil
}

func (h *stubHierarchyRepo) UpsertSubtheme(ctx context.Context, st *models.CartaSubtheme) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.upsertSubErr != nil {
		return h.upsertSubErr
	}
	cp := *st
	h.subthemes = append(h.subthemes, &cp)
	return nil
}

func (h *stubHierarchyRepo) SoftDeleteThemesNotIn(ctx context.Context, keep []string) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.softThemeErr != nil {
		return 0, h.softThemeErr
	}
	h.themeKeep = append([]string{}, keep...)
	return 1, nil
}

func (h *stubHierarchyRepo) SoftDeleteSubthemesNotInTheme(ctx context.Context, themeSlug string, keep []string) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.softSubErr != nil {
		return 0, h.softSubErr
	}
	if h.subthemeKeeps == nil {
		h.subthemeKeeps = map[string][]string{}
	}
	h.subthemeKeeps[themeSlug] = append([]string{}, keep...)
	return 1, nil
}

func (h *stubHierarchyRepo) PropagateHierarchyLabels(ctx context.Context, labels []models.CartaHierarchyLabel) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.propagateCalls++
	if h.propagateErr != nil {
		return 0, h.propagateErr
	}
	h.propagated = append([]models.CartaHierarchyLabel(nil), labels...)
	var n int64
	for _, label := range labels {
		n += int64(len(label.ServiceSlugs))
	}
	return n, nil
}

func (h *stubHierarchyRepo) RefreshHierarchyCounts(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refreshCalls++
	return h.refreshErr
}

func (h *stubHierarchyRepo) UpsertSlugAlias(ctx context.Context, oldSlug, canonicalSlug string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.aliases == nil {
		h.aliases = map[string]string{}
	}
	h.aliases[oldSlug] = canonicalSlug
	delete(h.aliases, canonicalSlug)
	return nil
}

func (h *stubHierarchyRepo) UpsertSlugAliases(ctx context.Context, canonicalSlug string, oldSlugs []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.aliases == nil {
		h.aliases = map[string]string{}
	}
	for _, old := range oldSlugs {
		if old == "" || old == canonicalSlug {
			continue
		}
		h.aliases[old] = canonicalSlug
	}
	delete(h.aliases, canonicalSlug)
	return nil
}

func (h *stubHierarchyRepo) DeleteSlugAlias(ctx context.Context, oldSlug string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.aliases != nil {
		delete(h.aliases, oldSlug)
	}
	return nil
}

func (h *stubHierarchyRepo) ReplaceHomeFeatured(ctx context.Context, items []models.CartaHomeFeatured) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.replaceFeaturedCalls++
	if h.replaceFeaturedErr != nil {
		return h.replaceFeaturedErr
	}
	h.homeFeatured = append([]models.CartaHomeFeatured{}, items...)
	return nil
}

func newTestSync(client *stubCartaClient, repo *stubSyncRepo) *SalesForceSyncService {
	return newSalesForceSyncService(client, repo, nil, "https://prefeitura.rio", 4)
}

func newTestSyncWithHierarchy(client *stubCartaClient, repo *stubSyncRepo, hier *stubHierarchyRepo) *SalesForceSyncService {
	return newSalesForceSyncService(client, repo, hier, "https://prefeitura.rio", 4)
}

// --- mapper -----------------------------------------------------------------

func TestMapCartaServiceDetail_Happy(t *testing.T) {
	item := MapCartaServiceDetail(sampleDetail("iptu-cobranca", "IPTU cobrança"), "https://prefeitura.rio")
	if item == nil {
		t.Fatal("nil item")
	}
	if item.ExternalID != "iptu-cobranca" || item.Source != models.SourceSalesForce || item.Type != models.TypeService {
		t.Fatalf("identity fields: %+v", item)
	}
	if item.Status != models.StatusActive {
		t.Fatalf("status=%s", item.Status)
	}
	if item.Modalidade != "hibrido" {
		t.Fatalf("modalidade=%s", item.Modalidade)
	}
	if item.URL != "https://example.com/svc" {
		t.Fatalf("url=%s", item.URL)
	}
	if !strings.Contains(item.ShortDesc, "Resumo") || strings.Contains(item.ShortDesc, "<p>") {
		t.Fatalf("short_desc should be stripped HTML: %q", item.ShortDesc)
	}
	if !strings.Contains(item.Description, "Descrição completa") {
		t.Fatalf("description missing content: %q", item.Description)
	}
	if !strings.Contains(item.Description, "Documentos: RG, CPF") {
		t.Fatalf("description missing docs: %q", item.Description)
	}
	if item.SourceUpdatedAt == nil {
		t.Fatal("expected SourceUpdatedAt")
	}
	tags := strings.Join(item.Tags, ",")
	if !strings.Contains(tags, "Tributos") || !strings.Contains(tags, "IPTU") {
		t.Fatalf("tags=%v", item.Tags)
	}
	if item.ThemeSlug != "tributos" || item.SubthemeSlug != "iptu" {
		t.Fatalf("hierarchy slugs: theme=%q subtheme=%q", item.ThemeSlug, item.SubthemeSlug)
	}
}

// As observações de custo/prazo foram removidas do contrato: mesmo que o
// upstream ainda as envie, elas não chegam ao source_data.
func TestMapCartaServiceDetail_DropsRemovedNotesKeys(t *testing.T) {
	var d clients.CartaServiceDetail
	payload := `{"slug":"iptu-notas","name":"IPTU notas","info":{"cost":"Pago","costNotes":"obs custo","serviceDeadlineNotes":"obs prazo"}}`
	if err := json.Unmarshal([]byte(payload), &d); err != nil {
		t.Fatal(err)
	}

	item := MapCartaServiceDetail(&d, "https://prefeitura.rio")
	if item == nil {
		t.Fatal("nil item")
	}
	var raw struct {
		Info map[string]any `json:"info"`
	}
	if err := json.Unmarshal(item.SourceData, &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"costNotes", "serviceDeadlineNotes"} {
		if _, ok := raw.Info[key]; ok {
			t.Fatalf("chave %q não deveria estar no source_data", key)
		}
	}
	if raw.Info["cost"] != "Pago" {
		t.Fatalf("cost=%v", raw.Info["cost"])
	}
}

// Custo em texto livre: costValueText é persistido, costValue fica null e a tag
// de custo é o cost ("Pago").
func TestMapCartaServiceDetail_CostValueText(t *testing.T) {
	d := sampleDetail("alvara-darm", "Alvará com DARM")
	cost, text := "Pago", "Pagamento de DARM"
	d.Info.Cost = &cost
	d.Info.IsFree = false
	d.Info.CostValue = nil
	d.Info.CostValueText = &text

	item := MapCartaServiceDetail(d, "https://prefeitura.rio")
	if item == nil {
		t.Fatal("nil item")
	}
	var raw struct {
		Info map[string]any `json:"info"`
	}
	if err := json.Unmarshal(item.SourceData, &raw); err != nil {
		t.Fatal(err)
	}
	if raw.Info["costValueText"] != text {
		t.Fatalf("costValueText=%v", raw.Info["costValueText"])
	}
	if v, ok := raw.Info["costValue"]; !ok || v != nil {
		t.Fatalf("costValue deveria ser null, got %v (presente=%v)", v, ok)
	}
	var hasPago, hasGratuito bool
	for _, tag := range item.Tags {
		hasPago = hasPago || tag == "Pago"
		hasGratuito = hasGratuito || tag == "Gratuito"
	}
	if !hasPago || hasGratuito {
		t.Fatalf("tags=%v", item.Tags)
	}
}

func TestMapCartaServiceDetail_PreservesActiveCategoryFlags(t *testing.T) {
	d := sampleDetail("iptu-2026", "IPTU 2026")
	d.Flags = clients.CartaServiceFlags{
		AllowsAnonymity:        true,
		AllowTicketSubmission:  true,
		ActiveCategoryConfigID: "a0Xconfig123",
		ActiveCategoryName:     "Solicitação IPTU",
	}
	item := MapCartaServiceDetail(d, "https://prefeitura.rio")
	if item == nil {
		t.Fatal("nil item")
	}
	var stored clients.CartaServiceDetail
	if err := json.Unmarshal(item.SourceData, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Flags.ActiveCategoryConfigID != "a0Xconfig123" {
		t.Fatalf("activeCategoryConfigId=%q", stored.Flags.ActiveCategoryConfigID)
	}
	if stored.Flags.ActiveCategoryName != "Solicitação IPTU" {
		t.Fatalf("activeCategoryName=%q", stored.Flags.ActiveCategoryName)
	}
}

func TestMapCartaServiceDetail_PreservesSiciCode(t *testing.T) {
	code := "1552"
	d := sampleDetail("reparo-de-luminaria", "Reparo de luminária")
	d.ResponsibleOrgUnitSiciCode = &code

	item := MapCartaServiceDetail(d, "https://prefeitura.rio")
	if item == nil {
		t.Fatal("nil item")
	}
	if item.SiciCode != "1552" {
		t.Fatalf("SiciCode=%q", item.SiciCode)
	}
	var stored clients.CartaServiceDetail
	if err := json.Unmarshal(item.SourceData, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.ResponsibleOrgUnitSiciCode == nil || *stored.ResponsibleOrgUnitSiciCode != "1552" {
		t.Fatalf("source_data sici=%v", stored.ResponsibleOrgUnitSiciCode)
	}
}

func TestMapCartaServiceDetail_NullSiciCodeStaysNull(t *testing.T) {
	d := sampleDetail("sem-orgao", "Sem órgão")
	d.ResponsibleOrgUnitSiciCode = nil

	item := MapCartaServiceDetail(d, "https://prefeitura.rio")
	if item == nil {
		t.Fatal("nil item")
	}
	if item.SiciCode != "" {
		t.Fatalf("SiciCode should be empty, got %q", item.SiciCode)
	}
	var raw map[string]any
	if err := json.Unmarshal(item.SourceData, &raw); err != nil {
		t.Fatal(err)
	}
	v, ok := raw["responsibleOrgUnitSiciCode"]
	if !ok {
		t.Fatal("responsibleOrgUnitSiciCode missing from source_data")
	}
	if v != nil {
		t.Fatalf("expected JSON null, got %#v", v)
	}
	var stored clients.CartaServiceDetail
	if err := json.Unmarshal(item.SourceData, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.ResponsibleOrgUnitSiciCode != nil {
		t.Fatalf("null must not become empty string, got %q", *stored.ResponsibleOrgUnitSiciCode)
	}
}

func TestMapCartaServiceDetail_BlankSiciCodeIsAbsence(t *testing.T) {
	blank := "  "
	d := sampleDetail("blank-sici", "Blank SICI")
	d.ResponsibleOrgUnitSiciCode = &blank

	item := MapCartaServiceDetail(d, "https://prefeitura.rio")
	if item == nil {
		t.Fatal("nil item")
	}
	if item.SiciCode != "" {
		t.Fatalf("blank SiciCode should normalize to empty, got %q", item.SiciCode)
	}
}

func TestMapCartaServiceDetail_DraftAndURLFallback(t *testing.T) {
	d := sampleDetail("meu-servico", "Meu Serviço")
	d.ArticleStatus = "Draft"
	d.Buttons = nil
	item := MapCartaServiceDetail(d, "https://prefeitura.rio")
	if item.Status != models.StatusDraft {
		t.Fatalf("status=%s", item.Status)
	}
	if item.URL != "https://prefeitura.rio/servicos/meu-servico" {
		t.Fatalf("url=%s", item.URL)
	}
}

func TestMapCartaServiceDetail_NilOrEmpty(t *testing.T) {
	if MapCartaServiceDetail(nil, "") != nil {
		t.Fatal("nil detail should return nil")
	}
	if MapCartaServiceDetail(&clients.CartaServiceDetail{Name: "x"}, "") != nil {
		t.Fatal("empty slug should return nil")
	}
	if MapCartaServiceDetail(&clients.CartaServiceDetail{Slug: "x"}, "") != nil {
		t.Fatal("empty name should return nil")
	}
}

func TestStripHTML(t *testing.T) {
	got := stripHTML(`<p>Olá <b>mundo</b></p>`)
	if got != "Olá mundo" {
		t.Fatalf("got %q", got)
	}
	if stripHTML("") != "" {
		t.Fatal("empty")
	}
}

func TestFilterServicesNeedingDetail(t *testing.T) {
	listed := []clients.CartaServiceListItem{
		sampleListItem("old", "2026-01-01T00:00:00.000Z"),
		sampleListItem("new", "2026-08-20T00:00:00.000Z"),
		sampleListItem("nodate", ""),
	}
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	full := filterServicesNeedingDetail(listed, time.Time{})
	if len(full) != 3 {
		t.Fatalf("full want 3 got %d", len(full))
	}

	delta := filterServicesNeedingDetail(listed, since)
	slugs := map[string]bool{}
	for _, i := range delta {
		slugs[i.Slug] = true
	}
	if !slugs["new"] || !slugs["nodate"] || slugs["old"] {
		t.Fatalf("delta filter unexpected: %v", slugs)
	}
}

// --- sync -------------------------------------------------------------------

func TestFullSync_HappyPath(t *testing.T) {
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "Tributos"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "IPTU"}}},
		services: map[string][]clients.CartaServiceListItem{
			"iptu": {sampleListItem("svc-a", "2026-08-20T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{
			"svc-a": sampleDetail("svc-a", "Serviço A"),
		},
	}
	repo := &stubSyncRepo{orphanCount: 2}
	svc := newTestSync(client, repo)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(repo.upserted) != 1 || repo.upserted[0].ExternalID != "svc-a" {
		t.Fatalf("upserted=%v", repo.upserted)
	}
	if repo.cursor == nil || repo.cursor.LastSyncAt == nil {
		t.Fatal("cursor not advanced")
	}
	if repo.cursor.LastDeltaToken != cartaSyncVersion {
		t.Fatalf("cursor deveria gravar a versão do mapeamento %q, got %q", cartaSyncVersion, repo.cursor.LastDeltaToken)
	}
	if len(repo.orphanKept) != 1 || repo.orphanKept[0] != "svc-a" {
		t.Fatalf("orphanKept=%v", repo.orphanKept)
	}
	if len(repo.eventUpdates) == 0 || repo.eventUpdates[len(repo.eventUpdates)-1] != models.SyncStatusCompleted {
		t.Fatalf("eventUpdates=%v", repo.eventUpdates)
	}
}

func TestFullSync_RedirectKeepsCanonicalInSeen(t *testing.T) {
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "Tributos"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "IPTU"}}},
		services: map[string][]clients.CartaServiceListItem{
			"iptu": {sampleListItem("old-slug", "2026-08-20T00:00:00.000Z")},
		},
		redirects: map[string]string{"old-slug": "new-slug"},
		details: map[string]*clients.CartaServiceDetail{
			"new-slug": sampleDetail("new-slug", "Serviço novo"),
		},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(repo.upserted) != 1 || repo.upserted[0].ExternalID != "new-slug" {
		t.Fatalf("upserted=%v", repo.upserted)
	}
	if len(repo.orphanKept) != 1 || repo.orphanKept[0] != "new-slug" {
		t.Fatalf("orphanKept must keep canonical, got %v", repo.orphanKept)
	}
	if hier.aliases["old-slug"] != "new-slug" {
		t.Fatalf("aliases=%v", hier.aliases)
	}
}

func TestResolveSeenSlugs(t *testing.T) {
	listed := []clients.CartaServiceListItem{
		{Slug: "a"},
		{Slug: "old"},
		{Slug: ""},
	}
	got := resolveSeenSlugs(listed, map[string]string{"old": "canonical"})
	if len(got) != 2 || got[0] != "a" || got[1] != "canonical" {
		t.Fatalf("got=%v", got)
	}
}

func TestDeltaSync_FetchesOnlyChanged(t *testing.T) {
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
		services: map[string][]clients.CartaServiceListItem{
			"iptu": {
				sampleListItem("old-svc", "2026-01-01T00:00:00.000Z"),
				sampleListItem("new-svc", "2026-08-20T00:00:00.000Z"),
			},
		},
		details: map[string]*clients.CartaServiceDetail{
			"new-svc": sampleDetail("new-svc", "Novo"),
			"old-svc": sampleDetail("old-svc", "Velho"),
		},
	}
	repo := &stubSyncRepo{
		cursor: &models.SalesForceSyncCursor{LastSyncAt: &since, LastDeltaToken: cartaSyncVersion},
	}
	svc := newTestSync(client, repo)

	if err := svc.DeltaSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(client.getCalls) != 1 || client.getCalls[0] != "new-svc" {
		t.Fatalf("expected only new-svc detail fetch, got %v", client.getCalls)
	}
	if len(repo.upserted) != 1 || repo.upserted[0].ExternalID != "new-svc" {
		t.Fatalf("upserted=%v", len(repo.upserted))
	}
	// Delta soft-deleta órfãos com base na listagem completa (não só nos detalhes buscados).
	if len(repo.orphanKept) != 2 {
		t.Fatalf("delta SoftDeleteActiveNotIn keep=%v", repo.orphanKept)
	}
	kept := map[string]bool{}
	for _, id := range repo.orphanKept {
		kept[id] = true
	}
	if !kept["old-svc"] || !kept["new-svc"] {
		t.Fatalf("expected keep old-svc+new-svc, got %v", repo.orphanKept)
	}
}

func newLastFullTestClient() *stubCartaClient {
	return &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
		services:  map[string][]clients.CartaServiceListItem{"iptu": {sampleListItem("svc", "2026-01-01T00:00:00.000Z")}},
		details:   map[string]*clients.CartaServiceDetail{"svc": sampleDetail("svc", "S")},
	}
}

func TestLastFullSyncAt_RecordedByFullSyncAndKeptByDelta(t *testing.T) {
	repo := &stubSyncRepo{}
	svc := newTestSync(newLastFullTestClient(), repo)

	if got, err := svc.LastFullSyncAt(context.Background()); err != nil || !got.IsZero() {
		t.Fatalf("sem cursor: got %v, %v; esperado zero time", got, err)
	}

	before := time.Now().UTC().Add(-time.Second)
	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	full, err := svc.LastFullSyncAt(context.Background())
	if err != nil || full.Before(before) {
		t.Fatalf("FullSync deveria gravar last_full_at: got %v, %v", full, err)
	}

	if err := svc.DeltaSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	afterDelta, _ := svc.LastFullSyncAt(context.Background())
	if !afterDelta.Equal(full) {
		t.Fatalf("delta não pode mexer em last_full_at: %v -> %v", full, afterDelta)
	}
}

func TestLastFullSyncAt_DeltaFallbackToFullRecordsIt(t *testing.T) {
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	repo := &stubSyncRepo{cursor: &models.SalesForceSyncCursor{LastSyncAt: &since, LastDeltaToken: ""}} // versão antiga
	svc := newTestSync(newLastFullTestClient(), repo)

	if err := svc.DeltaSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.LastFullSyncAt(context.Background()); got.IsZero() {
		t.Fatal("o full disparado pelo DeltaSync (versão nova) deveria gravar last_full_at")
	}
}

func TestLastFullSyncAt_FailedFullDoesNotRecord(t *testing.T) {
	client := newLastFullTestClient()
	client.details = map[string]*clients.CartaServiceDetail{} // detalhe falha
	repo := &stubSyncRepo{}
	svc := newTestSync(client, repo)

	if err := svc.FullSync(context.Background()); err == nil {
		t.Fatal("esperava erro do full")
	}
	if got, _ := svc.LastFullSyncAt(context.Background()); !got.IsZero() {
		t.Fatalf("full com falha não deveria gravar last_full_at, got %v", got)
	}
}

func TestLastFullSyncAt_PropagatesRepoError(t *testing.T) {
	repo := &stubSyncRepo{cursorErr: errors.New("banco fora")}
	svc := newTestSync(newLastFullTestClient(), repo)
	if _, err := svc.LastFullSyncAt(context.Background()); err == nil {
		t.Fatal("esperava erro do repositório")
	}
}

func TestDeltaSync_SoftDeletesServiceRemovedFromListing(t *testing.T) {
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	// Serviço "excluído no painel" já não aparece na listagem; só o keeper permanece.
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
		services: map[string][]clients.CartaServiceListItem{
			"iptu": {sampleListItem("keeper-svc", "2026-01-01T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{
			"keeper-svc": sampleDetail("keeper-svc", "Keeper"),
		},
	}
	repo := &stubSyncRepo{
		cursor:      &models.SalesForceSyncCursor{LastSyncAt: &since, LastDeltaToken: cartaSyncVersion},
		orphanCount: 1,
	}
	svc := newTestSync(client, repo)

	if err := svc.DeltaSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(client.getCalls) != 0 {
		t.Fatalf("delta sem mudanças de detalhe não deveria buscar GetService, got %v", client.getCalls)
	}
	if len(repo.orphanKept) != 1 || repo.orphanKept[0] != "keeper-svc" {
		t.Fatalf("SoftDeleteActiveNotIn should keep only listed services, got %v", repo.orphanKept)
	}
}

func TestDeltaSync_NoCursorFallsBackToFull(t *testing.T) {
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "t", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"t": {{Slug: "s", Name: "S"}}},
		services:  map[string][]clients.CartaServiceListItem{"s": {sampleListItem("a", "2026-08-20T00:00:00.000Z")}},
		details:   map[string]*clients.CartaServiceDetail{"a": sampleDetail("a", "A")},
	}
	repo := &stubSyncRepo{cursorErr: errors.New("no rows")}
	svc := newTestSync(client, repo)

	if err := svc.DeltaSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(repo.orphanKept) != 1 {
		t.Fatal("full sync should soft-delete orphans")
	}
}

// Cursor de antes do versionamento (last_delta_token vazio) ou de uma versão
// anterior do mapeamento: o DeltaSync precisa reprocessar tudo (FullSync), mesmo
// os serviços sem lastModified novo, para preencher os campos que o mapeamento
// passou a extrair (ex.: sici_code), e então gravar a versão atual.
func TestDeltaSync_OutdatedMappingVersionRunsFullSync(t *testing.T) {
	for _, token := range []string{"", "1", "2"} {
		t.Run("token="+token, func(t *testing.T) {
			since := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
			code := "1552"
			oldDetail := sampleDetail("old-svc", "Velho")
			oldDetail.ResponsibleOrgUnitSiciCode = &code
			olderDetail := sampleDetail("older-svc", "Mais velho")
			olderDetail.ResponsibleOrgUnitSiciCode = &code
			client := &stubCartaClient{
				themes:    []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
				subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
				services: map[string][]clients.CartaServiceListItem{
					"iptu": {
						sampleListItem("old-svc", "2026-01-01T00:00:00.000Z"),
						sampleListItem("older-svc", "2025-05-01T00:00:00.000Z"),
					},
				},
				details: map[string]*clients.CartaServiceDetail{
					"old-svc":   oldDetail,
					"older-svc": olderDetail,
				},
			}
			repo := &stubSyncRepo{
				cursor: &models.SalesForceSyncCursor{LastSyncAt: &since, LastDeltaToken: token},
			}
			svc := newTestSync(client, repo)

			if err := svc.DeltaSync(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(client.getCalls) != 2 {
				t.Fatalf("versão antiga deveria buscar o detalhe de todos os serviços, got %v", client.getCalls)
			}
			if len(repo.upserted) != 2 {
				t.Fatalf("upserted=%d, esperado 2", len(repo.upserted))
			}
			for _, item := range repo.upserted {
				if item.SiciCode != "1552" {
					t.Fatalf("item %s sem sici_code após o reprocessamento", item.ExternalID)
				}
			}
			if len(repo.events) == 0 || repo.events[0].EventType != models.SyncTypeFullSync {
				t.Fatalf("evento deveria ser full_sync, got %+v", repo.events)
			}
			if repo.cursor == nil || repo.cursor.LastDeltaToken != cartaSyncVersion {
				t.Fatalf("cursor deveria gravar a versão %q, got %+v", cartaSyncVersion, repo.cursor)
			}

			// Com a versão gravada, o próximo DeltaSync volta a ser incremental.
			client.getCalls = nil
			if err := svc.DeltaSync(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(client.getCalls) != 0 {
				t.Fatalf("DeltaSync seguinte não deveria buscar detalhes sem mudança, got %v", client.getCalls)
			}
			if last := repo.events[len(repo.events)-1]; last.EventType != models.SyncTypeDeltaSync {
				t.Fatalf("segunda sync deveria ser delta_sync, got %s", last.EventType)
			}
		})
	}
}

// Full sync que falha não grava a versão: a próxima sync tenta o FullSync de novo.
func TestDeltaSync_OutdatedVersionFailureKeepsCursor(t *testing.T) {
	since := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	client := &stubCartaClient{listErr: errors.New("cloudhub fora")}
	repo := &stubSyncRepo{
		cursor: &models.SalesForceSyncCursor{LastSyncAt: &since, LastDeltaToken: ""},
	}
	svc := newTestSync(client, repo)

	if err := svc.DeltaSync(context.Background()); err == nil {
		t.Fatal("esperava erro da listagem")
	}
	if repo.cursor.LastDeltaToken != "" || !repo.cursor.LastSyncAt.Equal(since) {
		t.Fatalf("cursor não deveria mudar após falha, got %+v", repo.cursor)
	}
}

func TestFullSync_ListError(t *testing.T) {
	client := &stubCartaClient{listErr: errors.New("boom")}
	repo := &stubSyncRepo{}
	svc := newTestSync(client, repo)

	err := svc.FullSync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("want list error, got %v", err)
	}
	if repo.eventUpdates[len(repo.eventUpdates)-1] != models.SyncStatusFailed {
		t.Fatalf("status=%v", repo.eventUpdates)
	}
}

func TestFullSync_PartialDetailFailure(t *testing.T) {
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "t", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"t": {{Slug: "s", Name: "S"}}},
		services: map[string][]clients.CartaServiceListItem{
			"s": {
				sampleListItem("ok", "2026-08-20T00:00:00.000Z"),
				sampleListItem("missing", "2026-08-20T00:00:00.000Z"),
			},
		},
		details: map[string]*clients.CartaServiceDetail{
			"ok": sampleDetail("ok", "OK"),
		},
	}
	repo := &stubSyncRepo{}
	svc := newTestSync(client, repo)

	err := svc.FullSync(context.Background())
	if err == nil {
		t.Fatal("expected failure due to missing detail")
	}
	if len(repo.upserted) != 1 {
		t.Fatalf("should upsert successful ones, got %d", len(repo.upserted))
	}
	// Cursor não avança em falha
	if repo.cursor != nil {
		t.Fatal("cursor should not advance on failed sync")
	}
}

func TestFullSync_UpsertError(t *testing.T) {
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "t", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"t": {{Slug: "s", Name: "S"}}},
		services:  map[string][]clients.CartaServiceListItem{"s": {sampleListItem("a", "2026-08-20T00:00:00.000Z")}},
		details:   map[string]*clients.CartaServiceDetail{"a": sampleDetail("a", "A")},
	}
	repo := &stubSyncRepo{upsertErr: errors.New("db down")}
	svc := newTestSync(client, repo)

	if err := svc.FullSync(context.Background()); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("want upsert error, got %v", err)
	}
}

func TestFullSync_EmptyListingSkipsOrphanDelete(t *testing.T) {
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "t", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"t": {}},
	}
	repo := &stubSyncRepo{orphanCount: 99}
	svc := newTestSync(client, repo)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(repo.orphanKept) != 0 {
		t.Fatal("should skip SoftDelete when listing is empty")
	}
}

func TestFullSync_DeduplicatesSlugAcrossSubthemes(t *testing.T) {
	client := &stubCartaClient{
		themes: []clients.CartaTheme{{Slug: "t", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{
			"t": {{Slug: "s1"}, {Slug: "s2"}},
		},
		services: map[string][]clients.CartaServiceListItem{
			"s1": {sampleListItem("shared", "2026-08-20T00:00:00.000Z")},
			"s2": {sampleListItem("shared", "2026-08-20T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{
			"shared": sampleDetail("shared", "Shared"),
		},
	}
	repo := &stubSyncRepo{}
	svc := newTestSync(client, repo)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(client.getCalls) != 1 {
		t.Fatalf("want 1 detail fetch, got %v", client.getCalls)
	}
}

func TestSyncRecord_HappyAndRedirect(t *testing.T) {
	detail := sampleDetail("new", "Novo")
	detail.SlugHistory = []string{"legacy-slug"}
	client := &stubCartaClient{
		redirects: map[string]string{"old": "new"},
		details:   map[string]*clients.CartaServiceDetail{"new": detail},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{}
	svc := newSalesForceSyncService(client, repo, hier, "https://prefeitura.rio", 2)

	if err := svc.SyncRecord(context.Background(), "old"); err != nil {
		t.Fatal(err)
	}
	if len(repo.upserted) != 1 || repo.upserted[0].ExternalID != "new" {
		t.Fatalf("upserted=%v", repo.upserted)
	}
	if len(repo.softDeleted) != 1 || repo.softDeleted[0] != "old" {
		t.Fatalf("softDeleted=%v", repo.softDeleted)
	}
	if hier.aliases["old"] != "new" {
		t.Fatalf("alias from 301: %v", hier.aliases)
	}
	if hier.aliases["legacy-slug"] != "new" {
		t.Fatalf("alias from slugHistory: %v", hier.aliases)
	}
}

func TestSyncRecord_NotFoundSoftDeletes(t *testing.T) {
	client := &stubCartaClient{details: map[string]*clients.CartaServiceDetail{}}
	repo := &stubSyncRepo{}
	svc := newTestSync(client, repo)

	if err := svc.SyncRecord(context.Background(), "gone"); err != nil {
		t.Fatal(err)
	}
	if len(repo.softDeleted) != 1 || repo.softDeleted[0] != "gone" {
		t.Fatalf("softDeleted=%v", repo.softDeleted)
	}
}

func TestSyncRecord_EmptySlug(t *testing.T) {
	svc := newTestSync(&stubCartaClient{}, &stubSyncRepo{})
	if err := svc.SyncRecord(context.Background(), "  "); err == nil {
		t.Fatal("expected error")
	}
}

func TestFullSync_PersistsHierarchy(t *testing.T) {
	client := &stubCartaClient{
		themes: []clients.CartaTheme{
			{Slug: "tributos", Name: "Tributos", SubthemesCount: 1, PublishedServices: 1},
			{Slug: "saude", Name: "Saúde", SubthemesCount: 0, PublishedServices: 0},
		},
		subthemes: map[string][]clients.CartaSubtheme{
			"tributos": {{Slug: "iptu", Name: "IPTU", PublishedServices: 1}},
			"saude":    {},
		},
		services: map[string][]clients.CartaServiceListItem{
			"iptu": {sampleListItem("svc-a", "2026-08-20T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{
			"svc-a": sampleDetail("svc-a", "Serviço A"),
		},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hier.themes) != 2 {
		t.Fatalf("themes upserted=%d", len(hier.themes))
	}
	if len(hier.subthemes) != 1 || hier.subthemes[0].Slug != "iptu" || hier.subthemes[0].ThemeSlug != "tributos" {
		t.Fatalf("subthemes=%v", hier.subthemes)
	}
	if len(hier.themeKeep) != 2 {
		t.Fatalf("themeKeep=%v", hier.themeKeep)
	}
	if keep := hier.subthemeKeeps["tributos"]; len(keep) != 1 || keep[0] != "iptu" {
		t.Fatalf("subthemeKeeps=%v", hier.subthemeKeeps)
	}
	if keep := hier.subthemeKeeps["saude"]; keep == nil || len(keep) != 0 {
		t.Fatalf("saude subthemeKeeps=%v", hier.subthemeKeeps)
	}
	if hier.refreshCalls != 1 {
		t.Fatalf("refreshCalls=%d", hier.refreshCalls)
	}
	if len(repo.upserted) != 1 || repo.upserted[0].ThemeSlug != "tributos" {
		t.Fatalf("catalog theme_slug=%v", repo.upserted)
	}
}

func TestFullSync_AbortsWhenSubthemesEmptyButCountPositive(t *testing.T) {
	client := &stubCartaClient{
		themes: []clients.CartaTheme{
			{Slug: "transparencia-1", Name: "Transparência", SubthemesCount: 3, PublishedServices: 8},
			{Slug: "tributos", Name: "Tributos", SubthemesCount: 1, PublishedServices: 1},
		},
		subthemes: map[string][]clients.CartaSubtheme{
			"transparencia-1": {}, // resposta vazia inconsistente com SubthemesCount
			"tributos":        {{Slug: "iptu", Name: "IPTU", PublishedServices: 1}},
		},
		services: map[string][]clients.CartaServiceListItem{
			"iptu": {sampleListItem("svc-a", "2026-08-20T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{
			"svc-a": sampleDetail("svc-a", "Serviço A"),
		},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	err := svc.FullSync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "transparencia-1") || !strings.Contains(err.Error(), "vazia") {
		t.Fatalf("err=%v", err)
	}
	if repo.cursor != nil {
		t.Fatal("cursor não deve avançar com hierarquia incompleta")
	}
	if hier.subthemeKeeps != nil {
		t.Fatalf("não deve soft-deletar subtemas após falha: %v", hier.subthemeKeeps)
	}
	if len(repo.orphanKept) != 0 {
		t.Fatal("SoftDeleteActiveNotIn não deve rodar com hierarquia incompleta")
	}
}

func TestFullSync_SoftDeletesSubthemesPerTheme(t *testing.T) {
	client := &stubCartaClient{
		themes: []clients.CartaTheme{
			{Slug: "transparencia-1", Name: "Transparência", SubthemesCount: 2, PublishedServices: 2},
			{Slug: "tributos", Name: "Tributos", SubthemesCount: 1, PublishedServices: 1},
		},
		subthemes: map[string][]clients.CartaSubtheme{
			"transparencia-1": {
				{Slug: "acesso-a-informacao", Name: "Acesso à informação", PublishedServices: 1},
				{Slug: "anticorrupcao", Name: "Anticorrupção", PublishedServices: 1},
			},
			"tributos": {{Slug: "iptu", Name: "IPTU", PublishedServices: 1}},
		},
		services: map[string][]clients.CartaServiceListItem{
			"acesso-a-informacao": {sampleListItem("svc-lai", "2026-08-20T00:00:00.000Z")},
			"anticorrupcao":       {sampleListItem("svc-ac", "2026-08-20T00:00:00.000Z")},
			"iptu":                {sampleListItem("svc-iptu", "2026-08-20T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{
			"svc-lai":  sampleDetail("svc-lai", "LAI"),
			"svc-ac":   sampleDetail("svc-ac", "AC"),
			"svc-iptu": sampleDetail("svc-iptu", "IPTU"),
		},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := hier.subthemeKeeps["transparencia-1"]; len(got) != 2 {
		t.Fatalf("transparencia keep=%v", got)
	}
	if got := hier.subthemeKeeps["tributos"]; len(got) != 1 || got[0] != "iptu" {
		t.Fatalf("tributos keep=%v", got)
	}
	if len(hier.subthemeKeeps) != 2 {
		t.Fatalf("subthemeKeeps=%v", hier.subthemeKeeps)
	}
}

func TestFullSync_ReplacesHomeFeatured(t *testing.T) {
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
		services:  map[string][]clients.CartaServiceListItem{"iptu": {sampleListItem("svc-a", "2026-08-20T00:00:00.000Z")}},
		details:   map[string]*clients.CartaServiceDetail{"svc-a": sampleDetail("svc-a", "A")},
		homeFeatured: []models.CartaHomeFeatured{
			{Slug: "iptu-2026", Name: "IPTU 2026", Position: 1, ThemeSlug: "tributos"},
			{Slug: "", Name: "sem slug", Position: 2},
			{Slug: "outra", Name: "Outra", Position: 3, ThemeSlug: "saude"},
		},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{
		homeFeatured: []models.CartaHomeFeatured{{Slug: "old", Position: 9}},
	}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hier.replaceFeaturedCalls != 1 {
		t.Fatalf("replaceFeaturedCalls=%d", hier.replaceFeaturedCalls)
	}
	if len(hier.homeFeatured) != 2 {
		t.Fatalf("homeFeatured=%v", hier.homeFeatured)
	}
	if hier.homeFeatured[0].Slug != "iptu-2026" || hier.homeFeatured[1].Slug != "outra" {
		t.Fatalf("order/slugs=%v", hier.homeFeatured)
	}
	if len(repo.upserted) != 1 {
		t.Fatalf("hierarchy sync should continue, upserted=%d", len(repo.upserted))
	}
}

func TestFullSync_HomeFeaturedFetchFailureKeepsPrevious(t *testing.T) {
	client := &stubCartaClient{
		themes:          []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
		subthemes:       map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
		services:        map[string][]clients.CartaServiceListItem{"iptu": {sampleListItem("svc-a", "2026-08-20T00:00:00.000Z")}},
		details:         map[string]*clients.CartaServiceDetail{"svc-a": sampleDetail("svc-a", "A")},
		homeFeaturedErr: errors.New("cloudhub timeout"),
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{
		homeFeatured: []models.CartaHomeFeatured{{Slug: "kept", Position: 1}},
	}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hier.replaceFeaturedCalls != 0 {
		t.Fatalf("replace must not run on fetch failure, calls=%d", hier.replaceFeaturedCalls)
	}
	if len(hier.homeFeatured) != 1 || hier.homeFeatured[0].Slug != "kept" {
		t.Fatalf("previous snapshot lost: %v", hier.homeFeatured)
	}
	if len(repo.upserted) != 1 {
		t.Fatalf("hierarchy sync should continue, upserted=%d", len(repo.upserted))
	}
}

func TestFullSync_HomeFeaturedEmptyClearsSnapshot(t *testing.T) {
	client := &stubCartaClient{
		themes:       []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
		subthemes:    map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
		services:     map[string][]clients.CartaServiceListItem{"iptu": {sampleListItem("svc-a", "2026-08-20T00:00:00.000Z")}},
		details:      map[string]*clients.CartaServiceDetail{"svc-a": sampleDetail("svc-a", "A")},
		homeFeatured: []models.CartaHomeFeatured{},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{
		homeFeatured: []models.CartaHomeFeatured{{Slug: "old", Position: 1}},
	}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hier.replaceFeaturedCalls != 1 {
		t.Fatalf("replaceFeaturedCalls=%d", hier.replaceFeaturedCalls)
	}
	if len(hier.homeFeatured) != 0 {
		t.Fatalf("want cleared snapshot, got %v", hier.homeFeatured)
	}
}

func TestFullSync_HomeFeaturedReplaceFailureKeepsPrevious(t *testing.T) {
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
		services:  map[string][]clients.CartaServiceListItem{"iptu": {sampleListItem("svc-a", "2026-08-20T00:00:00.000Z")}},
		details:   map[string]*clients.CartaServiceDetail{"svc-a": sampleDetail("svc-a", "A")},
		homeFeatured: []models.CartaHomeFeatured{
			{Slug: "novo", Name: "Novo", Position: 1},
		},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{
		homeFeatured:       []models.CartaHomeFeatured{{Slug: "kept", Position: 1}},
		replaceFeaturedErr: errors.New("db write failed"),
	}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hier.replaceFeaturedCalls != 1 {
		t.Fatalf("replaceFeaturedCalls=%d", hier.replaceFeaturedCalls)
	}
	if len(hier.homeFeatured) != 1 || hier.homeFeatured[0].Slug != "kept" {
		t.Fatalf("previous snapshot lost: %v", hier.homeFeatured)
	}
	if len(repo.upserted) != 1 {
		t.Fatalf("hierarchy sync should continue, upserted=%d", len(repo.upserted))
	}
}

func TestNormalizeHomeFeatured_DedupesSlugAndPosition(t *testing.T) {
	got := normalizeHomeFeatured([]models.CartaHomeFeatured{
		{Slug: "a", Position: 2, Name: "A2"},
		{Slug: "a", Position: 1, Name: "A1"},
		{Slug: "", Position: 9, Name: "skip"},
		{Slug: "b", Position: 1, Name: "B-conflict-pos"},
		{Slug: "c", Position: 3, Name: "C"},
	})
	if len(got) != 2 {
		t.Fatalf("len=%d got=%v", len(got), got)
	}
	if got[0].Slug != "a" || got[0].Position != 1 || got[0].Name != "A1" {
		t.Fatalf("want slug a @1 A1, got %+v", got[0])
	}
	if got[1].Slug != "c" || got[1].Position != 3 {
		t.Fatalf("want slug c @3, got %+v", got[1])
	}
}

func TestFullSync_HierarchyUpsertError(t *testing.T) {
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
		services:  map[string][]clients.CartaServiceListItem{},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{upsertThemeErr: errors.New("theme db down")}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	err := svc.FullSync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "theme db down") {
		t.Fatalf("err=%v", err)
	}
	if repo.cursor != nil {
		t.Fatal("cursor não deve avançar quando a listagem falha")
	}
	if len(repo.orphanKept) != 0 {
		t.Fatal("SoftDeleteActiveNotIn não deve ser chamado quando a listagem falha")
	}
}

func TestFullSync_SubthemeListErrorAbortaSync(t *testing.T) {
	client := &stubCartaClient{
		themes: []clients.CartaTheme{
			{Slug: "tributos", Name: "Tributos"},
			{Slug: "saude", Name: "Saúde"},
		},
		subthemes: map[string][]clients.CartaSubtheme{
			"tributos": {{Slug: "iptu", Name: "IPTU"}},
			"saude":    {{Slug: "vacinas", Name: "Vacinas"}},
		},
		services: map[string][]clients.CartaServiceListItem{
			"iptu":    {sampleListItem("svc-iptu", "2026-08-20T00:00:00.000Z")},
			"vacinas": {sampleListItem("svc-vacinas", "2026-08-20T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{
			"svc-iptu":    sampleDetail("svc-iptu", "IPTU Cobrança"),
			"svc-vacinas": sampleDetail("svc-vacinas", "Vacinas"),
		},
	}
	perThemeErr := &stubCartaClientPerThemeErr{
		stubCartaClient: client,
		failTheme:       "saude",
	}
	repo := &stubSyncRepo{}
	svc := newSalesForceSyncService(perThemeErr, repo, nil, "https://prefeitura.rio", 4)

	err := svc.FullSync(context.Background())
	if err == nil {
		t.Fatal("sync deve falhar quando qualquer tema falha na listagem")
	}
	if repo.cursor != nil {
		t.Fatal("cursor não deve avançar quando a listagem falha")
	}
	if len(repo.orphanKept) != 0 {
		t.Fatal("SoftDeleteActiveNotIn não deve ser chamado quando a listagem falha")
	}
	if len(repo.upserted) != 0 {
		t.Fatalf("nenhum item deve ser indexado quando a listagem é parcial; upserted=%v", repo.upserted)
	}
}

type stubCartaClientPerThemeErr struct {
	*stubCartaClient
	failTheme string
}

func (s *stubCartaClientPerThemeErr) ListAllSubthemes(ctx context.Context, themeSlug string) ([]clients.CartaSubtheme, error) {
	if themeSlug == s.failTheme {
		return nil, fmt.Errorf("lista subtemas de %q: context deadline exceeded", themeSlug)
	}
	return s.stubCartaClient.ListAllSubthemes(ctx, themeSlug)
}

func TestDeltaSync_SkipsHierarchySoftDelete(t *testing.T) {
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	client := &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "T"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "I"}}},
		services: map[string][]clients.CartaServiceListItem{
			"iptu": {sampleListItem("new-svc", "2026-08-20T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{
			"new-svc": sampleDetail("new-svc", "Novo"),
		},
	}
	repo := &stubSyncRepo{cursor: &models.SalesForceSyncCursor{LastSyncAt: &since, LastDeltaToken: cartaSyncVersion}}
	hier := &stubHierarchyRepo{}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.DeltaSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hier.themes) == 0 || len(hier.subthemes) == 0 {
		t.Fatal("expected hierarchy upserts on delta")
	}
	if hier.themeKeep != nil || hier.subthemeKeeps != nil {
		t.Fatalf("delta must not soft-delete hierarchy: themes=%v subs=%v", hier.themeKeep, hier.subthemeKeeps)
	}
	if hier.refreshCalls != 1 {
		t.Fatalf("refreshCalls=%d", hier.refreshCalls)
	}
}

func TestDeltaSync_PropagatesHierarchyRenameWithoutDetailFetch(t *testing.T) {
	since := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	// Serviço com LastModified anterior ao cursor → to_fetch=0, mas o nome do tema mudou.
	client := &stubCartaClient{
		themes: []clients.CartaTheme{
			{Slug: "cultura-e-lazer", Name: "Cultura e Lazer", SubthemesCount: 1, PublishedServices: 1},
		},
		subthemes: map[string][]clients.CartaSubtheme{
			"cultura-e-lazer": {{Slug: "audiovisual-1", Name: "Audiovisual", PublishedServices: 1}},
		},
		services: map[string][]clients.CartaServiceListItem{
			"audiovisual-1": {sampleListItem("cine-rio", "2026-08-01T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{},
	}
	repo := &stubSyncRepo{cursor: &models.SalesForceSyncCursor{LastSyncAt: &since, LastDeltaToken: cartaSyncVersion}}
	hier := &stubHierarchyRepo{}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.DeltaSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(repo.upserted) != 0 {
		t.Fatalf("não deve re-fetch/upsert detalhe: upserted=%d", len(repo.upserted))
	}
	if hier.propagateCalls != 1 {
		t.Fatalf("propagateCalls=%d", hier.propagateCalls)
	}
	if len(hier.propagated) != 1 {
		t.Fatalf("propagated=%v", hier.propagated)
	}
	got := hier.propagated[0]
	if got.ThemeSlug != "cultura-e-lazer" || got.ThemeName != "Cultura e Lazer" {
		t.Fatalf("theme label=%+v", got)
	}
	if got.SubthemeSlug != "audiovisual-1" || got.SubthemeName != "Audiovisual" {
		t.Fatalf("subtheme label=%+v", got)
	}
	if len(got.ServiceSlugs) != 1 || got.ServiceSlugs[0] != "cine-rio" {
		t.Fatalf("service slugs=%v", got.ServiceSlugs)
	}
}

func TestSyncRecord_UpsertsHierarchy(t *testing.T) {
	client := &stubCartaClient{
		details: map[string]*clients.CartaServiceDetail{
			"svc-a": sampleDetail("svc-a", "Serviço A"),
		},
	}
	repo := &stubSyncRepo{}
	hier := &stubHierarchyRepo{}
	svc := newTestSyncWithHierarchy(client, repo, hier)

	if err := svc.SyncRecord(context.Background(), "svc-a"); err != nil {
		t.Fatal(err)
	}
	if len(hier.themes) != 1 || hier.themes[0].Slug != "tributos" {
		t.Fatalf("themes=%v", hier.themes)
	}
	if len(hier.subthemes) != 1 || hier.subthemes[0].Slug != "iptu" {
		t.Fatalf("subthemes=%v", hier.subthemes)
	}
}

func TestMapCartaTargetAudience_EdgeCases(t *testing.T) {
	raw := mapCartaTargetAudience([]string{"Pessoa PCD", "Idoso", "Mulher", "Publico_em_geral", "População preta"})
	var ta models.TargetAudienceData
	if err := json.Unmarshal(raw, &ta); err != nil {
		t.Fatal(err)
	}
	if len(ta.Deficiencia) == 0 || len(ta.FaixaEtaria) == 0 || len(ta.Genero) == 0 {
		t.Fatalf("audience mapping incomplete: %+v", ta)
	}
	if len(ta.Outros) != 1 || ta.Outros[0] != "Publico_em_geral" {
		t.Fatalf("expected Publico_em_geral in Outros, got %+v", ta.Outros)
	}
	if len(ta.Etnia) != 1 || ta.Etnia[0] != "População preta" {
		t.Fatalf("expected etnia mapping, got %+v", ta.Etnia)
	}
	empty := mapCartaTargetAudience(nil)
	if string(empty) != "{}" {
		t.Fatalf("empty=%s", empty)
	}
}

func TestBuildCartaDescription_SkipsDuplicateSummary(t *testing.T) {
	same := "<p>Mesmo texto</p>"
	detail := &clients.CartaServiceDetail{
		Info: clients.CartaServiceInfo{
			Summary:         same,
			FullDescription: same,
		},
		HowToRequest: clients.CartaHowToRequest{
			Instructions: "<p>Passo a passo</p>",
			RequiredDocs: []string{"RG"},
		},
	}
	desc := buildCartaDescription(detail)
	if strings.Count(desc, "Mesmo texto") != 0 {
		t.Fatalf("full description should be omitted when equal to summary: %q", desc)
	}
	if !strings.Contains(desc, "Passo a passo") || !strings.Contains(desc, "Documentos: RG") {
		t.Fatalf("expected howto/docs in description: %q", desc)
	}
}

// --- evento de sync (sync_events) --------------------------------------------

func singleServiceClient() *stubCartaClient {
	return &stubCartaClient{
		themes:    []clients.CartaTheme{{Slug: "tributos", Name: "Tributos"}},
		subthemes: map[string][]clients.CartaSubtheme{"tributos": {{Slug: "iptu", Name: "IPTU"}}},
		services: map[string][]clients.CartaServiceListItem{
			"iptu": {sampleListItem("svc-a", "2026-08-20T00:00:00.000Z")},
		},
		details: map[string]*clients.CartaServiceDetail{
			"svc-a": sampleDetail("svc-a", "Serviço A"),
		},
	}
}

// sync_events.metadata é JSONB NOT NULL: o evento do SalesForce precisa levar um
// metadata não nulo, senão o INSERT falha e a fonte some de /admin/sync/status.
func TestFullSync_RecordsSalesForceEventWithMetadata(t *testing.T) {
	repo := &stubSyncRepo{orphanCount: 0}
	svc := newTestSync(singleServiceClient(), repo)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(repo.events) != 1 {
		t.Fatalf("RecordSyncEvent calls=%d want 1", len(repo.events))
	}
	ev := repo.events[0]
	if ev.Source != models.SourceSalesForce || ev.EventType != models.SyncTypeFullSync || ev.Status != models.SyncStatusStarted {
		t.Fatalf("evento inesperado: source=%q type=%q status=%q", ev.Source, ev.EventType, ev.Status)
	}
	if ev.Metadata == nil || !json.Valid(ev.Metadata) {
		t.Fatalf("metadata deve ser JSON não nulo, got %q", string(ev.Metadata))
	}
	if len(repo.updateIDs) != 1 || repo.updateIDs[0] != 1 {
		t.Fatalf("UpdateSyncEvent deve atualizar o id registrado (1), got %v", repo.updateIDs)
	}
	if repo.eventUpdates[0] != models.SyncStatusCompleted {
		t.Fatalf("status=%v want completed", repo.eventUpdates)
	}
}

// Sem evento registrado não há linha a atualizar: nada de UpdateSyncEvent no id 0,
// e a falha do registro não derruba a sync.
func TestFullSync_RecordEventErrorSkipsUpdate(t *testing.T) {
	repo := &stubSyncRepo{recordErr: errors.New("insert sync_events falhou")}
	svc := newTestSync(singleServiceClient(), repo)

	if err := svc.FullSync(context.Background()); err != nil {
		t.Fatalf("a sync não deve falhar pelo registro do evento: %v", err)
	}
	if len(repo.upserted) != 1 {
		t.Fatalf("upserted=%d want 1", len(repo.upserted))
	}
	if len(repo.updateIDs) != 0 {
		t.Fatalf("UpdateSyncEvent não deve rodar sem evento registrado, got ids %v", repo.updateIDs)
	}
}

// Sync interrompida (contexto cancelado) grava o desfecho mesmo assim, para o
// evento não ficar em "started" para sempre.
func TestFullSync_CanceledContextStillFinishesEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &stubCartaClient{listErr: context.Canceled}
	repo := &stubSyncRepo{}
	svc := newTestSync(client, repo)

	if err := svc.FullSync(ctx); err == nil {
		t.Fatal("esperava erro da sync cancelada")
	}
	if len(repo.eventUpdates) != 1 || repo.eventUpdates[0] != models.SyncStatusFailed {
		t.Fatalf("eventUpdates=%v want [failed]", repo.eventUpdates)
	}
	if repo.updateCtxErrs[0] != nil {
		t.Fatalf("UpdateSyncEvent recebeu contexto cancelado (%v): o evento ficaria em started", repo.updateCtxErrs[0])
	}
}
