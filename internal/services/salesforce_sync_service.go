package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/sync/errgroup"

	"github.com/prefeitura-rio/app-catalogo/internal/clients"
	"github.com/prefeitura-rio/app-catalogo/internal/models"
	"github.com/prefeitura-rio/app-catalogo/internal/repository"
)

const (
	cartaServicosCursorObjectType = "carta_servicos"
	defaultDetailConcurrency      = 8
	maxDetailConcurrency          = 32
	defaultListConcurrency        = 8

	// cartaSyncVersion é a versão do mapeamento CloudHub → catalog_items, gravada
	// no cursor (last_delta_token, que a API da Carta não usa) a cada sync completa.
	// O DeltaSync só reprocessa serviços com lastModified/lastPublished novo; quando
	// o mapeamento passa a extrair um campo novo, os itens já sincronizados só o
	// recebem num FullSync. Suba esta versão nessa hora: o próximo DeltaSync (o
	// inicial do worker, logo depois do deploy, ou o do tick seguinte) encontra a
	// versão antiga no cursor e executa um FullSync, uma única vez. Se o full
	// agendado já estiver vencido no startup, o worker roda o FullSync direto e
	// o efeito é o mesmo.
	//
	// Histórico: "" (antes do versionamento); "2" (responsibleOrgUnitSiciCode → sici_code);
	// "3" (costValueText; chaves costNotes/serviceDeadlineNotes removidas do
	// source_data; cost sem "A combinar").
	cartaSyncVersion = "3"
)

var htmlTagPattern = regexp.MustCompile(`(?i)<[^>]*>`)

type cartaServicosAPI interface {
	ListAllThemes(ctx context.Context, includeEmpty bool) ([]clients.CartaTheme, error)
	ListAllSubthemes(ctx context.Context, themeSlug string) ([]clients.CartaSubtheme, error)
	ListAllServicesBySubtheme(ctx context.Context, subthemeSlug string) ([]clients.CartaServiceListItem, error)
	ListHomeFeatured(ctx context.Context) ([]models.CartaHomeFeatured, error)
	GetService(ctx context.Context, slug string) (*clients.CartaServiceDetail, error)
	GetServiceCanonical(ctx context.Context, slug string) (*clients.CartaServiceDetail, string, error)
}

type cartaSyncRepository interface {
	RecordSyncEvent(ctx context.Context, event *models.SyncEvent) (int64, error)
	UpdateSyncEvent(ctx context.Context, id int64, status models.SyncEventStatus, processed, failed int, errMsg string, durationMs int) error
	GetSalesForceCursor(ctx context.Context, objectType string) (*models.SalesForceSyncCursor, error)
	UpsertSalesForceCursor(ctx context.Context, objectType string, lastSyncAt time.Time, deltaToken string, lastFullAt *time.Time) error
	Upsert(ctx context.Context, item *models.CatalogItem) error
	UpsertBatch(ctx context.Context, items []*models.CatalogItem) (int, error)
	SoftDelete(ctx context.Context, source models.ItemSource, externalID string) error
	SoftDeleteActiveNotIn(ctx context.Context, source models.ItemSource, keepExternalIDs []string) (int64, error)
}

type cartaHierarchyRepository interface {
	UpsertTheme(ctx context.Context, theme *models.CartaTheme) error
	UpsertSubtheme(ctx context.Context, st *models.CartaSubtheme) error
	SoftDeleteThemesNotIn(ctx context.Context, keep []string) (int64, error)
	SoftDeleteSubthemesNotInTheme(ctx context.Context, themeSlug string, keep []string) (int64, error)
	PropagateHierarchyLabels(ctx context.Context, labels []models.CartaHierarchyLabel) (int64, error)
	RefreshHierarchyCounts(ctx context.Context) error
	UpsertSlugAlias(ctx context.Context, oldSlug, canonicalSlug string) error
	UpsertSlugAliases(ctx context.Context, canonicalSlug string, oldSlugs []string) error
	DeleteSlugAlias(ctx context.Context, oldSlug string) error
	ReplaceHomeFeatured(ctx context.Context, items []models.CartaHomeFeatured) error
}

// themeSubthemeKeep associa os subtemas listados de um tema para soft-delete escopado.
type themeSubthemeKeep struct {
	themeSlug string
	keep      []string
}

// SalesForceSyncService sincroniza a Carta de Serviços (API CloudHub) para catalog_items.
type SalesForceSyncService struct {
	client            cartaServicosAPI
	repo              cartaSyncRepository
	hierarchy         cartaHierarchyRepository
	baseServiceURL    string
	detailConcurrency int
}

func NewSalesForceSyncService(
	client *clients.CartaServicosClient,
	repo *repository.CatalogItemRepository,
	hierarchy *repository.CartaRepository,
	baseServiceURL string,
	detailConcurrency int,
) *SalesForceSyncService {
	return newSalesForceSyncService(client, repo, hierarchy, baseServiceURL, detailConcurrency)
}

func newSalesForceSyncService(
	client cartaServicosAPI,
	repo cartaSyncRepository,
	hierarchy cartaHierarchyRepository,
	baseServiceURL string,
	detailConcurrency int,
) *SalesForceSyncService {
	if detailConcurrency <= 0 {
		detailConcurrency = defaultDetailConcurrency
	}
	if detailConcurrency > maxDetailConcurrency {
		detailConcurrency = maxDetailConcurrency
	}
	return &SalesForceSyncService{
		client:            client,
		repo:              repo,
		hierarchy:         hierarchy,
		baseServiceURL:    strings.TrimRight(baseServiceURL, "/"),
		detailConcurrency: detailConcurrency,
	}
}

func (s *SalesForceSyncService) FullSync(ctx context.Context) error {
	return s.runSync(ctx, time.Time{}, models.SyncTypeFullSync)
}

// LastFullSyncAt devolve o horário do último full sync bem-sucedido da Carta
// (qualquer origem: agendado, manual ou o full que o DeltaSync dispara sozinho).
// O zero time significa que nenhum full foi registrado.
func (s *SalesForceSyncService) LastFullSyncAt(ctx context.Context) (time.Time, error) {
	cursor, err := s.repo.GetSalesForceCursor(ctx, cartaServicosCursorObjectType)
	if err != nil {
		return time.Time{}, err
	}
	if cursor == nil || cursor.LastFullAt == nil {
		return time.Time{}, nil
	}
	return *cursor.LastFullAt, nil
}

func (s *SalesForceSyncService) DeltaSync(ctx context.Context) error {
	cursor, err := s.repo.GetSalesForceCursor(ctx, cartaServicosCursorObjectType)
	if err != nil || cursor == nil || cursor.LastSyncAt == nil {
		log.Info().Msg("salesforce: cursor não encontrado, executando full sync")
		return s.FullSync(ctx)
	}
	if cursor.LastDeltaToken != cartaSyncVersion {
		log.Info().
			Str("cursor_version", cursor.LastDeltaToken).
			Str("current_version", cartaSyncVersion).
			Msg("salesforce: versão do mapeamento mudou desde a última sync, executando full sync")
		return s.FullSync(ctx)
	}
	return s.runSync(ctx, *cursor.LastSyncAt, models.SyncTypeDeltaSync)
}

func (s *SalesForceSyncService) SyncRecord(ctx context.Context, slug string) error {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return errors.New("salesforce: slug vazio")
	}

	detail, canonical, err := s.client.GetServiceCanonical(ctx, slug)
	if err != nil {
		if errors.Is(err, clients.ErrServiceNotFound) {
			return s.repo.SoftDelete(ctx, models.SourceSalesForce, slug)
		}
		return err
	}

	item := MapCartaServiceDetail(detail, s.baseServiceURL)
	if item == nil {
		return fmt.Errorf("salesforce: falha ao mapear serviço %q", canonical)
	}
	if err := s.repo.Upsert(ctx, item); err != nil {
		return err
	}
	if s.hierarchy != nil {
		if detail.ThemeSlug != "" {
			_ = s.hierarchy.UpsertTheme(ctx, &models.CartaTheme{
				Slug: detail.ThemeSlug,
				Name: coalesceCartaName(detail.ThemeName, detail.ThemeSlug),
			})
		}
		if detail.SubthemeSlug != "" && detail.ThemeSlug != "" {
			_ = s.hierarchy.UpsertSubtheme(ctx, &models.CartaSubtheme{
				Slug:      detail.SubthemeSlug,
				ThemeSlug: detail.ThemeSlug,
				Name:      coalesceCartaName(detail.SubthemeName, detail.SubthemeSlug),
			})
		}
		s.persistSlugAliases(ctx, detail, slug, canonical)
	}

	if canonical != slug {
		if softErr := s.repo.SoftDelete(ctx, models.SourceSalesForce, slug); softErr != nil {
			log.Warn().Err(softErr).Str("old_slug", slug).Str("new_slug", canonical).
				Msg("salesforce: falha ao SoftDelete slug antigo após redirect")
		}
	}
	return nil
}

func (s *SalesForceSyncService) runSync(ctx context.Context, since time.Time, eventType models.SyncEventType) error {
	isFull := since.IsZero()
	startedAt := time.Now()

	eventID, recordErr := s.repo.RecordSyncEvent(ctx, &models.SyncEvent{
		Source:    models.SourceSalesForce,
		EventType: eventType,
		Status:    models.SyncStatusStarted,
		StartedAt: startedAt,
		// sync_events.metadata é JSONB NOT NULL e o pgx envia RawMessage nil como NULL.
		Metadata: json.RawMessage(`{}`),
	})
	ev := syncEventRef{id: eventID, recorded: recordErr == nil}
	if recordErr != nil {
		log.Warn().Err(recordErr).Str("event_type", string(eventType)).
			Msg("salesforce: falha ao registrar evento de sync")
	}

	log.Info().
		Bool("full", isFull).
		Time("since", since).
		Msg("salesforce: iniciando sync")

	s.syncHomeFeatured(ctx)

	listed, labels, err := s.listAndPersistHierarchy(ctx, isFull)
	if err != nil {
		s.finishEvent(ctx, ev, startedAt, models.SyncStatusFailed, 0, 0, err.Error())
		return err
	}

	// Propaga renomes/mudanças de tema e subtema para catalog_items mesmo quando
	// nenhum serviço precisa de re-fetch de detalhe (LastModified inalterado).
	if s.hierarchy != nil {
		if n, propErr := s.hierarchy.PropagateHierarchyLabels(ctx, labels); propErr != nil {
			log.Warn().Err(propErr).Msg("salesforce: falha ao propagar rótulos de hierarquia")
		} else if n > 0 {
			log.Info().Int64("updated", n).Msg("salesforce: rótulos de tema/subtema propagados")
		}
	}

	toFetch := filterServicesNeedingDetail(listed, since)
	log.Info().
		Int("listed", len(listed)).
		Int("to_fetch", len(toFetch)).
		Msg("salesforce: listagem concluída")

	details, redirects, fetchFailed, fetchErr := s.fetchDetails(ctx, toFetch)
	if fetchErr != nil && len(details) == 0 {
		s.finishEvent(ctx, ev, startedAt, models.SyncStatusFailed, 0, fetchFailed, fetchErr.Error())
		return fetchErr
	}

	items := make([]*models.CatalogItem, 0, len(details))
	mappingFailed := 0
	for _, d := range details {
		if item := MapCartaServiceDetail(d, s.baseServiceURL); item != nil {
			items = append(items, item)
		} else {
			mappingFailed++
		}
	}

	processed, upsertErr := s.repo.UpsertBatch(ctx, items)
	upsertFailed := len(items) - processed
	if upsertFailed < 0 {
		upsertFailed = 0
	}
	failed := fetchFailed + mappingFailed + upsertFailed
	if upsertErr != nil {
		s.finishEvent(ctx, ev, startedAt, models.SyncStatusFailed, processed, failed, upsertErr.Error())
		return upsertErr
	}

	if s.hierarchy != nil {
		for _, d := range details {
			if d == nil {
				continue
			}
			s.persistSlugAliases(ctx, d, "", d.Slug)
		}
	}

	var softErr error
	// Substitui slugs da listagem pelos canônicos descobertos via 301, para não
	// soft-deletar o serviço recém-gravado e manter o slug antigo ativo.
	seen := resolveSeenSlugs(listed, redirects)
	if len(seen) == 0 {
		log.Warn().Msg("salesforce: listagem retornou 0 serviços; SoftDelete de órfãos ignorado")
	} else if deactivated, err := s.repo.SoftDeleteActiveNotIn(ctx, models.SourceSalesForce, seen); err != nil {
		softErr = err
		log.Error().Err(err).Msg("salesforce: SoftDelete de órfãos falhou")
	} else if deactivated > 0 {
		log.Info().Int64("deactivated", deactivated).Msg("salesforce: órfãos SoftDeleted")
	}

	finalStatus := models.SyncStatusCompleted
	errMsg := ""
	var retErr error
	if softErr != nil {
		finalStatus = models.SyncStatusFailed
		errMsg = softErr.Error()
		retErr = softErr
	} else if fetchFailed > 0 {
		finalStatus = models.SyncStatusFailed
		errMsg = fmt.Sprintf("%d detalhe(s) falharam", fetchFailed)
		retErr = fmt.Errorf("salesforce: %s", errMsg)
	} else if fetchErr != nil {
		finalStatus = models.SyncStatusFailed
		errMsg = fetchErr.Error()
		retErr = fetchErr
	}

	if finalStatus == models.SyncStatusCompleted {
		now := time.Now().UTC()
		var lastFullAt *time.Time
		if isFull {
			lastFullAt = &now
		}
		if err := s.repo.UpsertSalesForceCursor(ctx, cartaServicosCursorObjectType, now, cartaSyncVersion, lastFullAt); err != nil {
			log.Warn().Err(err).Bool("full", isFull).Msg("salesforce: falha ao gravar o cursor da sync")
		}
		if s.hierarchy != nil {
			if err := s.hierarchy.RefreshHierarchyCounts(ctx); err != nil {
				log.Warn().Err(err).Msg("salesforce: falha ao recalcular contagens da hierarquia")
			}
		}
	} else {
		log.Warn().
			Int("failed", failed).
			Str("status", string(finalStatus)).
			Msg("salesforce: cursor não avançado devido a falhas — próximo sync re-tentará itens afetados")
	}

	s.finishEvent(ctx, ev, startedAt, finalStatus, processed, failed, errMsg)

	log.Info().
		Int("processed", processed).
		Int("failed", failed).
		Int("duration_ms", int(time.Since(startedAt).Milliseconds())).
		Msg("salesforce: sync concluído")

	return retErr
}

// syncEventUpdateTimeout limita a gravação do desfecho do evento de sync, que roda
// mesmo com o contexto da sync já cancelado (para o evento não ficar em "started").
const syncEventUpdateTimeout = 5 * time.Second

// syncEventRef é o evento de sync_events aberto por runSync. recorded é falso
// quando o INSERT falhou: aí não há linha a atualizar.
type syncEventRef struct {
	id       int64
	recorded bool
}

func (s *SalesForceSyncService) finishEvent(
	ctx context.Context,
	ev syncEventRef,
	startedAt time.Time,
	status models.SyncEventStatus,
	processed, failed int,
	errMsg string,
) {
	if !ev.recorded {
		return
	}
	updateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncEventUpdateTimeout)
	defer cancel()
	durationMs := int(time.Since(startedAt).Milliseconds())
	if err := s.repo.UpdateSyncEvent(updateCtx, ev.id, status, processed, failed, errMsg, durationMs); err != nil {
		log.Warn().Err(err).Int64("event_id", ev.id).Msg("salesforce: falha ao atualizar evento de sync")
	}
}

// syncHomeFeatured atualiza o snapshot editorial da home. Falhas não derrubam o sync.
func (s *SalesForceSyncService) syncHomeFeatured(ctx context.Context) {
	if s.hierarchy == nil {
		return
	}
	raw, err := s.client.ListHomeFeatured(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("salesforce: falha ao buscar home_featured; mantendo snapshot anterior")
		return
	}

	items := normalizeHomeFeatured(raw)
	if err := s.hierarchy.ReplaceHomeFeatured(ctx, items); err != nil {
		log.Warn().Err(err).Msg("salesforce: falha ao gravar home_featured; mantendo snapshot anterior")
		return
	}
	log.Info().Int("count", len(items)).Msg("salesforce: home_featured sincronizado")
}

// normalizeHomeFeatured remove slugs vazios, deduplica por slug (menor position)
// e garante positions únicas (mantém a primeira ocorrência).
func normalizeHomeFeatured(raw []models.CartaHomeFeatured) []models.CartaHomeFeatured {
	bySlug := make(map[string]models.CartaHomeFeatured, len(raw))
	slugOrder := make([]string, 0, len(raw))
	for _, item := range raw {
		slug := strings.TrimSpace(item.Slug)
		if slug == "" {
			continue
		}
		item.Slug = slug
		prev, seen := bySlug[slug]
		if !seen {
			bySlug[slug] = item
			slugOrder = append(slugOrder, slug)
			continue
		}
		if item.Position < prev.Position {
			bySlug[slug] = item
		}
	}

	items := make([]models.CartaHomeFeatured, 0, len(slugOrder))
	seenPos := make(map[int]struct{}, len(slugOrder))
	for _, slug := range slugOrder {
		item := bySlug[slug]
		if _, taken := seenPos[item.Position]; taken {
			continue
		}
		seenPos[item.Position] = struct{}{}
		items = append(items, item)
	}
	return items
}

type subthemeMeta struct {
	themeSlug    string
	themeName    string
	subthemeSlug string
	subthemeName string
}

func (s *SalesForceSyncService) listAndPersistHierarchy(ctx context.Context, isFull bool) ([]clients.CartaServiceListItem, []models.CartaHierarchyLabel, error) {
	themes, err := s.client.ListAllThemes(ctx, false)
	if err != nil {
		return nil, nil, fmt.Errorf("listar temas: %w", err)
	}

	var (
		subMu         sync.Mutex
		subMeta       []subthemeMeta
		themeKeep     []string
		subthemeKeeps []themeSubthemeKeep
		themeSeen     = make(map[string]struct{})
		subthemeSeen  = make(map[string]struct{})
	)

	var themeGroup errgroup.Group
	themeGroup.SetLimit(defaultListConcurrency)

	for _, theme := range themes {
		theme := theme
		if theme.Slug == "" {
			continue
		}
		themeGroup.Go(func() error {
			if s.hierarchy != nil {
				if err := s.hierarchy.UpsertTheme(ctx, &models.CartaTheme{
					Slug:              theme.Slug,
					Name:              theme.Name,
					SubthemesCount:    theme.SubthemesCount,
					PublishedServices: theme.PublishedServices,
				}); err != nil {
					return fmt.Errorf("upsert tema %q: %w", theme.Slug, err)
				}
			}

			subthemes, err := s.client.ListAllSubthemes(ctx, theme.Slug)
			if err != nil {
				return fmt.Errorf("listar subtemas de %q: %w", theme.Slug, err)
			}
			// CloudHub às vezes responde 200 com data vazia sob carga; não soft-delete
			// nem seguir com hierarquia incompleta quando o próprio tema declara subtemas.
			if theme.SubthemesCount > 0 && len(subthemes) == 0 {
				return fmt.Errorf(
					"listar subtemas de %q: CloudHub reporta subthemesCount=%d mas a listagem veio vazia",
					theme.Slug, theme.SubthemesCount,
				)
			}

			localSubs := make([]string, 0, len(subthemes))
			localMeta := make([]subthemeMeta, 0, len(subthemes))
			for _, st := range subthemes {
				if st.Slug == "" {
					continue
				}
				if s.hierarchy != nil {
					if err := s.hierarchy.UpsertSubtheme(ctx, &models.CartaSubtheme{
						Slug:              st.Slug,
						ThemeSlug:         theme.Slug,
						Name:              st.Name,
						PublishedServices: st.PublishedServices,
					}); err != nil {
						return fmt.Errorf("upsert subtema %q: %w", st.Slug, err)
					}
				}
				localSubs = append(localSubs, st.Slug)
				localMeta = append(localMeta, subthemeMeta{
					themeSlug:    theme.Slug,
					themeName:    theme.Name,
					subthemeSlug: st.Slug,
					subthemeName: st.Name,
				})
			}

			subMu.Lock()
			if _, ok := themeSeen[theme.Slug]; !ok {
				themeSeen[theme.Slug] = struct{}{}
				themeKeep = append(themeKeep, theme.Slug)
			}
			subthemeKeeps = append(subthemeKeeps, themeSubthemeKeep{
				themeSlug: theme.Slug,
				keep:      append([]string(nil), localSubs...),
			})
			for _, meta := range localMeta {
				if _, ok := subthemeSeen[meta.subthemeSlug]; !ok {
					subthemeSeen[meta.subthemeSlug] = struct{}{}
					subMeta = append(subMeta, meta)
				}
			}
			subMu.Unlock()
			return nil
		})
	}
	hierarchyErr := themeGroup.Wait()

	if isFull && s.hierarchy != nil && hierarchyErr == nil {
		if _, err := s.hierarchy.SoftDeleteThemesNotIn(ctx, themeKeep); err != nil {
			log.Warn().Err(err).Msg("salesforce: SoftDelete de temas órfãos falhou")
		}
		for _, sk := range subthemeKeeps {
			if _, err := s.hierarchy.SoftDeleteSubthemesNotInTheme(ctx, sk.themeSlug, sk.keep); err != nil {
				log.Warn().Err(err).Str("theme", sk.themeSlug).
					Msg("salesforce: SoftDelete de subtemas órfãos do tema falhou")
			}
		}
	}

	if hierarchyErr != nil {
		return nil, nil, hierarchyErr
	}

	var (
		svcMu    sync.Mutex
		seen     = make(map[string]struct{})
		all      []clients.CartaServiceListItem
		labels   = make([]models.CartaHierarchyLabel, 0, len(subMeta))
		listErr  error
		labelIdx = make(map[string]int, len(subMeta))
	)
	for _, meta := range subMeta {
		labelIdx[meta.subthemeSlug] = len(labels)
		labels = append(labels, models.CartaHierarchyLabel{
			ThemeSlug:    meta.themeSlug,
			ThemeName:    meta.themeName,
			SubthemeSlug: meta.subthemeSlug,
			SubthemeName: meta.subthemeName,
		})
	}

	var subGroup errgroup.Group
	subGroup.SetLimit(defaultListConcurrency)

	for _, meta := range subMeta {
		meta := meta
		subGroup.Go(func() error {
			services, err := s.client.ListAllServicesBySubtheme(ctx, meta.subthemeSlug)
			if err != nil {
				return fmt.Errorf("listar serviços de %q: %w", meta.subthemeSlug, err)
			}
			svcMu.Lock()
			defer svcMu.Unlock()
			idx := labelIdx[meta.subthemeSlug]
			for _, svc := range services {
				if svc.Slug == "" {
					continue
				}
				labels[idx].ServiceSlugs = append(labels[idx].ServiceSlugs, svc.Slug)
				if _, ok := seen[svc.Slug]; ok {
					continue
				}
				seen[svc.Slug] = struct{}{}
				all = append(all, svc)
			}
			return nil
		})
	}
	listErr = subGroup.Wait()

	return all, labels, listErr
}

func filterServicesNeedingDetail(listed []clients.CartaServiceListItem, since time.Time) []clients.CartaServiceListItem {
	if since.IsZero() {
		return listed
	}
	out := make([]clients.CartaServiceListItem, 0, len(listed)/4)
	for _, item := range listed {
		mod := item.EffectiveModifiedAt()
		if mod.IsZero() || mod.After(since) {
			out = append(out, item)
		}
	}
	return out
}

// fetchDetails busca detalhes em paralelo.
// Falha em um item não cancela o lote (degradação parcial): o errgroup só
// limita concorrência; as goroutines retornam nil de propósito.
// redirects mapeia slug da listagem → slug canônico quando houve 301.
func (s *SalesForceSyncService) fetchDetails(
	ctx context.Context,
	items []clients.CartaServiceListItem,
) ([]*clients.CartaServiceDetail, map[string]string, int, error) {
	if len(items) == 0 {
		return nil, nil, 0, nil
	}

	var (
		mu        sync.Mutex
		details   []*clients.CartaServiceDetail
		redirects = make(map[string]string)
		failed    int
		firstErr  error
	)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(s.detailConcurrency)

	for _, item := range items {
		item := item
		g.Go(func() error {
			detail, canonical, err := s.client.GetServiceCanonical(gctx, item.Slug)

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed++
				log.Error().Err(err).Str("slug", item.Slug).Msg("salesforce: falha ao buscar detalhe")
				if firstErr == nil {
					firstErr = err
				}
				return nil
			}
			details = append(details, detail)
			if item.Slug != canonical && canonical != "" {
				redirects[item.Slug] = canonical
			}
			return nil
		})
	}

	_ = g.Wait()

	if s.hierarchy != nil {
		for from, to := range redirects {
			if aliasErr := s.hierarchy.UpsertSlugAlias(ctx, from, to); aliasErr != nil {
				log.Warn().Err(aliasErr).Str("old_slug", from).Str("canonical", to).
					Msg("salesforce: falha ao gravar alias de redirect na listagem")
			}
		}
	}
	return details, redirects, failed, firstErr
}

// resolveSeenSlugs monta a lista de external_ids a preservar no SoftDelete,
// trocando slugs da listagem pelos canônicos quando houve redirect 301.
func resolveSeenSlugs(listed []clients.CartaServiceListItem, redirects map[string]string) []string {
	seen := make([]string, 0, len(listed))
	for _, item := range listed {
		if item.Slug == "" {
			continue
		}
		slug := item.Slug
		if to := strings.TrimSpace(redirects[slug]); to != "" {
			slug = to
		}
		seen = append(seen, slug)
	}
	return seen
}

// persistSlugAliases grava o mapeamento descoberto no sync (301 + slugHistory).
func (s *SalesForceSyncService) persistSlugAliases(
	ctx context.Context,
	detail *clients.CartaServiceDetail,
	requestedSlug, canonicalSlug string,
) {
	if s.hierarchy == nil || detail == nil {
		return
	}
	canonical := strings.TrimSpace(canonicalSlug)
	if canonical == "" {
		canonical = strings.TrimSpace(detail.Slug)
	}
	if canonical == "" {
		return
	}
	// Canônico não pode permanecer como old_slug (ciclo de redirect).
	if err := s.hierarchy.DeleteSlugAlias(ctx, canonical); err != nil {
		log.Warn().Err(err).Str("canonical", canonical).
			Msg("salesforce: falha ao limpar alias obsoleto do slug canônico")
	}
	if requested := strings.TrimSpace(requestedSlug); requested != "" && requested != canonical {
		if err := s.hierarchy.UpsertSlugAlias(ctx, requested, canonical); err != nil {
			log.Warn().Err(err).Str("old_slug", requested).Str("canonical", canonical).
				Msg("salesforce: falha ao gravar alias de redirect")
		}
	}
	if len(detail.SlugHistory) > 0 {
		if err := s.hierarchy.UpsertSlugAliases(ctx, canonical, detail.SlugHistory); err != nil {
			log.Warn().Err(err).Str("canonical", canonical).
				Msg("salesforce: falha ao gravar aliases de slugHistory")
		}
	}
}

func MapCartaServiceDetail(detail *clients.CartaServiceDetail, baseServiceURL string) *models.CatalogItem {
	if detail == nil || detail.Slug == "" || detail.Name == "" {
		return nil
	}

	// costNotes/serviceDeadlineNotes não existem em CartaServiceInfo: se o upstream
	// ainda as enviar, o decode as ignora e elas não chegam ao source_data.
	sourceData, _ := json.Marshal(detail)
	status := mapCartaArticleStatus(detail.ArticleStatus)

	var sourceUpdatedAt *time.Time
	if t := maxNonZeroTime(
		parseOptionalCartaTime(detail.LastModifiedDate),
		parseOptionalCartaTime(detail.LastPublishedDate),
	); t != nil {
		sourceUpdatedAt = t
	}

	var validFrom *time.Time
	if t := parseOptionalCartaTime(detail.LastPublishedDate); t != nil {
		validFrom = t
	} else if t := parseOptionalCartaTime(detail.CreatedDate); t != nil {
		validFrom = t
	}

	siciCode := ""
	if detail.ResponsibleOrgUnitSiciCode != nil {
		siciCode = strings.TrimSpace(*detail.ResponsibleOrgUnitSiciCode)
	}

	return &models.CatalogItem{
		ExternalID:      detail.Slug,
		Source:          models.SourceSalesForce,
		Type:            models.TypeService,
		Title:           detail.Name,
		Description:     buildCartaDescription(detail),
		ShortDesc:       stripHTML(detail.Info.Summary),
		Organization:    detail.ResponsibleOrgUnit,
		URL:             buildCartaServiceURL(detail, baseServiceURL),
		Modalidade:      inferCartaModalidade(detail.Channels),
		Status:          status,
		Tags:            buildCartaTags(detail),
		Bairros:         []string{},
		TargetAudience:  mapCartaTargetAudience(detail.Info.TargetAudience),
		SourceData:      sourceData,
		ThemeSlug:       detail.ThemeSlug,
		SubthemeSlug:    detail.SubthemeSlug,
		SiciCode:        siciCode,
		ValidFrom:       validFrom,
		SourceUpdatedAt: sourceUpdatedAt,
	}
}

func coalesceCartaName(name, fallback string) string {
	name = strings.TrimSpace(name)
	if name != "" {
		return name
	}
	return fallback
}

func mapCartaArticleStatus(status string) models.ItemStatus {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "online", "published", "ativo", "active":
		return models.StatusActive
	case "draft", "rascunho":
		return models.StatusDraft
	default:
		if status == "" {
			return models.StatusActive
		}
		return models.StatusInactive
	}
}

func buildCartaServiceURL(detail *clients.CartaServiceDetail, baseServiceURL string) string {
	for _, b := range detail.Buttons {
		if b.Enabled && isAllowedCartaURL(b.URL) {
			return strings.TrimSpace(b.URL)
		}
	}
	for _, b := range detail.Buttons {
		if isAllowedCartaURL(b.URL) {
			return strings.TrimSpace(b.URL)
		}
	}
	if detail.Slug != "" && baseServiceURL != "" {
		return strings.TrimRight(baseServiceURL, "/") + "/servicos/" + detail.Slug
	}
	return ""
}

func isAllowedCartaURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http"
}

func inferCartaModalidade(channels []clients.CartaChannel) string {
	hasDigital, hasPresencial := false, false
	for _, ch := range channels {
		switch strings.ToLower(strings.TrimSpace(ch.Type)) {
		case "digital":
			hasDigital = true
		case "presencial":
			hasPresencial = true
		}
	}
	switch {
	case hasDigital && hasPresencial:
		return "hibrido"
	case hasDigital:
		return "digital"
	case hasPresencial:
		return "presencial"
	default:
		return ""
	}
}

func buildCartaTags(detail *clients.CartaServiceDetail) []string {
	tags := make([]string, 0, 4)
	if detail.ThemeName != "" {
		tags = append(tags, detail.ThemeName)
	}
	if detail.SubthemeName != "" {
		tags = append(tags, detail.SubthemeName)
	}
	if detail.Info.Cost != nil && *detail.Info.Cost != "" {
		tags = append(tags, *detail.Info.Cost)
	} else if detail.Info.IsFree {
		tags = append(tags, "Gratuito")
	}
	if detail.ResponsibleOrgUnitShortName != "" {
		tags = append(tags, detail.ResponsibleOrgUnitShortName)
	}
	return tags
}

func buildCartaDescription(detail *clients.CartaServiceDetail) string {
	summary := stripHTML(detail.Info.Summary)
	fullDesc := stripHTML(detail.Info.FullDescription)

	parts := make([]string, 0, 4)
	if fullDesc != "" && fullDesc != summary {
		parts = append(parts, fullDesc)
	}
	if d := stripHTML(detail.HowToRequest.Instructions); d != "" {
		parts = append(parts, d)
	}
	if d := stripHTML(detail.HowToRequest.ServiceResult); d != "" {
		parts = append(parts, d)
	}
	if len(detail.HowToRequest.RequiredDocs) > 0 {
		parts = append(parts, "Documentos: "+strings.Join(detail.HowToRequest.RequiredDocs, ", "))
	}
	return strings.Join(parts, "\n\n")
}

func mapCartaTargetAudience(audiences []string) json.RawMessage {
	if len(audiences) == 0 {
		return json.RawMessage("{}")
	}

	ta := models.TargetAudienceData{}
	for _, p := range audiences {
		pl := strings.ToLower(p)
		switch {
		case strings.Contains(pl, "pcd") ||
			strings.Contains(pl, "deficiência") ||
			strings.Contains(pl, "deficiencia"):
			ta.Deficiencia = append(ta.Deficiencia, p)
		case strings.Contains(pl, "idoso") ||
			strings.Contains(pl, "terceira_idade") ||
			strings.Contains(pl, "terceira idade"):
			ta.FaixaEtaria = append(ta.FaixaEtaria, "60+")
		case strings.Contains(pl, "criança") ||
			strings.Contains(pl, "crianca") ||
			strings.Contains(pl, "menor"):
			ta.FaixaEtaria = append(ta.FaixaEtaria, "menor-18")
		case strings.Contains(pl, "mulher") ||
			strings.Contains(pl, "feminino"):
			ta.Genero = append(ta.Genero, p)
		case strings.Contains(pl, "pret") ||
			strings.Contains(pl, "pard") ||
			strings.Contains(pl, "branc") ||
			strings.Contains(pl, "indígena") ||
			strings.Contains(pl, "indigena") ||
			strings.Contains(pl, "amarel") ||
			strings.Contains(pl, "etnia") ||
			strings.Contains(pl, "raça") ||
			strings.Contains(pl, "raca"):
			ta.Etnia = append(ta.Etnia, p)
		default:
			ta.Outros = append(ta.Outros, p)
		}
	}

	raw, err := json.Marshal(ta)
	if err != nil {
		return json.RawMessage("{}")
	}
	return raw
}

func stripHTML(raw string) string {
	if raw == "" {
		return ""
	}
	plain := htmlTagPattern.ReplaceAllString(raw, " ")
	plain = html.UnescapeString(plain)
	plain = strings.Join(strings.Fields(plain), " ")
	return strings.TrimSpace(plain)
}

func parseOptionalCartaTime(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.000Z",
		"2006-01-02T15:04:05Z",
	}
	for _, f := range formats {
		if t, err := time.Parse(f, raw); err == nil {
			return &t
		}
	}
	return nil
}

func maxNonZeroTime(times ...*time.Time) *time.Time {
	var best *time.Time
	for _, t := range times {
		if t == nil {
			continue
		}
		if best == nil || t.After(*best) {
			best = t
		}
	}
	return best
}
