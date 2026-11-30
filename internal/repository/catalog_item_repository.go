package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

type CatalogItemRepository struct {
	db *pgxpool.Pool
}

func NewCatalogItemRepository(db *pgxpool.Pool) *CatalogItemRepository {
	return &CatalogItemRepository{db: db}
}

// Upsert insere ou atualiza um item do catálogo baseado em (source, external_id).
func (r *CatalogItemRepository) Upsert(ctx context.Context, item *models.CatalogItem) error {
	targetAudience, err := json.Marshal(item.TargetAudience)
	if err != nil || len(targetAudience) == 0 {
		targetAudience = []byte("{}")
	}

	sourceData, err := json.Marshal(item.SourceData)
	if err != nil || len(sourceData) == 0 {
		sourceData = []byte("{}")
	}

	tags := item.Tags
	if tags == nil {
		tags = []string{}
	}
	bairros := item.Bairros
	if bairros == nil {
		bairros = []string{}
	}

	_, err = r.db.Exec(ctx, `
		INSERT INTO catalog_items (
			external_id, source, type, title, description, short_desc,
			organization, url, image_url, target_audience, bairros,
			modalidade, status, tags, source_data, theme_slug, subtheme_slug,
			sici_code, valid_from, valid_until, source_updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11,
			$12, $13, $14, $15, NULLIF($16, ''), NULLIF($17, ''),
			NULLIF(TRIM($18), ''), $19, $20, $21
		)
		ON CONFLICT (source, external_id) DO UPDATE SET
			type             = EXCLUDED.type,
			title            = EXCLUDED.title,
			description      = EXCLUDED.description,
			short_desc       = EXCLUDED.short_desc,
			organization     = EXCLUDED.organization,
			url              = EXCLUDED.url,
			image_url        = EXCLUDED.image_url,
			target_audience  = EXCLUDED.target_audience,
			bairros          = EXCLUDED.bairros,
			modalidade       = EXCLUDED.modalidade,
			status           = EXCLUDED.status,
			tags             = EXCLUDED.tags,
			source_data      = EXCLUDED.source_data,
			theme_slug       = EXCLUDED.theme_slug,
			subtheme_slug    = EXCLUDED.subtheme_slug,
			sici_code        = EXCLUDED.sici_code,
			valid_from       = EXCLUDED.valid_from,
			valid_until      = EXCLUDED.valid_until,
			source_updated_at = EXCLUDED.source_updated_at,
			deleted_at       = NULL,
			updated_at       = NOW()
	`,
		item.ExternalID,
		string(item.Source),
		string(item.Type),
		item.Title,
		item.Description,
		item.ShortDesc,
		item.Organization,
		item.URL,
		item.ImageURL,
		targetAudience,
		bairros,
		item.Modalidade,
		string(item.Status),
		tags,
		sourceData,
		item.ThemeSlug,
		item.SubthemeSlug,
		item.SiciCode,
		item.ValidFrom,
		item.ValidUntil,
		item.SourceUpdatedAt,
	)
	return err
}

// UpsertBatch executa upserts em lote dentro de uma única transação.
func (r *CatalogItemRepository) UpsertBatch(ctx context.Context, items []*models.CatalogItem) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	count := 0
	for _, item := range items {
		tags := item.Tags
		if tags == nil {
			tags = []string{}
		}
		bairros := item.Bairros
		if bairros == nil {
			bairros = []string{}
		}

		targetAudience := item.TargetAudience
		if len(targetAudience) == 0 {
			targetAudience = json.RawMessage("{}")
		}
		sourceData := item.SourceData
		if len(sourceData) == 0 {
			sourceData = json.RawMessage("{}")
		}

		_, err := tx.Exec(ctx, `
			INSERT INTO catalog_items (
				external_id, source, type, title, description, short_desc,
				organization, url, image_url, target_audience, bairros,
				modalidade, status, tags, source_data, theme_slug, subtheme_slug,
				sici_code, valid_from, valid_until, source_updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10, $11,
				$12, $13, $14, $15, NULLIF($16, ''), NULLIF($17, ''),
				NULLIF(TRIM($18), ''), $19, $20, $21
			)
			ON CONFLICT (source, external_id) DO UPDATE SET
				type             = EXCLUDED.type,
				title            = EXCLUDED.title,
				description      = EXCLUDED.description,
				short_desc       = EXCLUDED.short_desc,
				organization     = EXCLUDED.organization,
				url              = EXCLUDED.url,
				image_url        = EXCLUDED.image_url,
				target_audience  = EXCLUDED.target_audience,
				bairros          = EXCLUDED.bairros,
				modalidade       = EXCLUDED.modalidade,
				status           = EXCLUDED.status,
				tags             = EXCLUDED.tags,
				source_data      = EXCLUDED.source_data,
				theme_slug       = EXCLUDED.theme_slug,
				subtheme_slug    = EXCLUDED.subtheme_slug,
				sici_code        = EXCLUDED.sici_code,
				valid_from       = EXCLUDED.valid_from,
				valid_until      = EXCLUDED.valid_until,
				source_updated_at = EXCLUDED.source_updated_at,
				deleted_at       = NULL,
				updated_at       = NOW()
		`,
			item.ExternalID,
			string(item.Source),
			string(item.Type),
			item.Title,
			item.Description,
			item.ShortDesc,
			item.Organization,
			item.URL,
			item.ImageURL,
			targetAudience,
			bairros,
			item.Modalidade,
			string(item.Status),
			tags,
			sourceData,
			item.ThemeSlug,
			item.SubthemeSlug,
			item.SiciCode,
			item.ValidFrom,
			item.ValidUntil,
			item.SourceUpdatedAt,
		)
		if err != nil {
			return count, err
		}
		count++
	}

	return count, tx.Commit(ctx)
}

// GetItemsWithoutEmbedding retorna itens ativos sem embedding para backfill.
func (r *CatalogItemRepository) GetItemsWithoutEmbedding(ctx context.Context, limit int) ([]*models.CatalogItem, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, external_id, source, type, title, description, short_desc,
			organization, url, image_url, target_audience, bairros,
			modalidade, status, tags, source_data,
			COALESCE(theme_slug, ''), COALESCE(subtheme_slug, ''),
			valid_from, valid_until, source_updated_at, created_at, updated_at
		FROM catalog_items
		WHERE embedding IS NULL
		  AND deleted_at IS NULL
		  AND status = 'active'
		ORDER BY updated_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []*models.CatalogItem
	for rows.Next() {
		item, err := scanCatalogItemFromRows(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// UpdateEmbedding salva o embedding de um item.
func (r *CatalogItemRepository) UpdateEmbedding(ctx context.Context, id string, vectorLiteral string) error {
	_, err := r.db.Exec(ctx,
		`UPDATE catalog_items SET embedding = $2::vector WHERE id = $1::uuid`,
		id, vectorLiteral,
	)
	return err
}

// GetJourneyBoosts retorna um mapa de item_id → boost para itens que são vizinhos
// de jornada dos itemIDs fornecidos. O boost é `weight * 0.20`.
func (r *CatalogItemRepository) GetJourneyBoosts(ctx context.Context, fromItemIDs []string) (map[string]float64, error) {
	if len(fromItemIDs) == 0 {
		return map[string]float64{}, nil
	}

	rows, err := r.db.Query(ctx, `
		SELECT ci.id::text, MAX(j.weight) * 0.20 AS boost
		FROM catalog_item_journeys j
		JOIN catalog_items from_ci
			ON from_ci.external_id = j.from_external_id
			AND from_ci.source::text = j.from_source
		JOIN catalog_items ci
			ON ci.external_id = j.to_external_id
			AND ci.source::text = j.to_source
		WHERE from_ci.id::text = ANY($1)
		  AND ci.deleted_at IS NULL
		  AND ci.status = 'active'
		GROUP BY ci.id
	`, fromItemIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	boosts := make(map[string]float64)
	for rows.Next() {
		var id string
		var boost float64
		if err := rows.Scan(&id, &boost); err != nil {
			return nil, err
		}
		boosts[id] = boost
	}
	return boosts, rows.Err()
}

// SoftDelete marca um item como deletado.
func (r *CatalogItemRepository) SoftDelete(ctx context.Context, source models.ItemSource, externalID string) error {
	_, err := r.db.Exec(ctx,
		`UPDATE catalog_items SET deleted_at = NOW(), status = 'inactive' WHERE source = $1 AND external_id = $2`,
		string(source), externalID,
	)
	return err
}

// SoftDeleteActiveNotIn soft-deletes active items for a source whose external_id
// is not in keepExternalIDs. Used after a complete full-sync snapshot.
func (r *CatalogItemRepository) SoftDeleteActiveNotIn(ctx context.Context, source models.ItemSource, keepExternalIDs []string) (int64, error) {
	if keepExternalIDs == nil {
		keepExternalIDs = []string{}
	}
	tag, err := r.db.Exec(ctx, `
		UPDATE catalog_items
		SET deleted_at = NOW(), status = 'inactive'
		WHERE source = $1
		  AND deleted_at IS NULL
		  AND status = 'active'
		  AND NOT (external_id = ANY($2::text[]))
	`, string(source), keepExternalIDs)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// GetBySourceAndExternalID busca um item pelo source + external_id.
func (r *CatalogItemRepository) GetBySourceAndExternalID(ctx context.Context, source models.ItemSource, externalID string) (*models.CatalogItem, error) {
	row := r.db.QueryRow(ctx, `
		SELECT id, external_id, source, type, title, description, short_desc,
			organization, url, image_url, target_audience, bairros,
			modalidade, status, tags, source_data,
			COALESCE(theme_slug, ''), COALESCE(subtheme_slug, ''),
			valid_from, valid_until, source_updated_at, created_at, updated_at
		FROM catalog_items
		WHERE source = $1 AND external_id = $2 AND deleted_at IS NULL
	`, string(source), externalID)

	return scanCatalogItem(row)
}

// GetCandidates retorna itens ativos de tipos específicos para scoring de recomendação.
func (r *CatalogItemRepository) GetCandidates(ctx context.Context, types []models.ItemType, limit int) ([]*models.CatalogItem, error) {
	typeStrs := make([]string, len(types))
	for i, t := range types {
		typeStrs[i] = string(t)
	}

	rows, err := r.db.Query(ctx, getCandidatesSQL, typeStrs, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []*models.CatalogItem
	for rows.Next() {
		item, err := scanCatalogItemFromRows(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// GetByID busca um item pelo ID.
func (r *CatalogItemRepository) GetByID(ctx context.Context, id uuid.UUID) (*models.CatalogItem, error) {
	row := r.db.QueryRow(ctx, `
		SELECT id, external_id, source, type, title, description, short_desc,
			organization, url, image_url, target_audience, bairros,
			modalidade, status, tags, source_data,
			COALESCE(theme_slug, ''), COALESCE(subtheme_slug, ''),
			valid_from, valid_until, source_updated_at, created_at, updated_at
		FROM catalog_items
		WHERE id = $1 AND deleted_at IS NULL
	`, id)
	return scanCatalogItem(row)
}

// GetPublicByID returns only an item eligible for public discovery.
func (r *CatalogItemRepository) GetPublicByID(ctx context.Context, id uuid.UUID) (*models.CatalogItem, error) {
	row := r.db.QueryRow(ctx, getPublicByIDSQL, id)
	return scanCatalogItem(row)
}

// inForceSQL é a condição de vigência de um item: já começou (valid_from no
// passado ou ausente) e ainda não terminou (valid_until no futuro ou ausente).
// prefix é o alias da tabela com o ponto ("ci.") ou "" sem alias. Toda leitura
// de descoberta (detalhe público, busca, candidatos de recomendação) a aplica,
// para que um item não apareça antes do início nem depois do fim da vigência
// (DEV-609).
func inForceSQL(prefix string) string {
	return "(" + prefix + "valid_from IS NULL OR " + prefix + "valid_from <= NOW())" +
		" AND (" + prefix + "valid_until IS NULL OR " + prefix + "valid_until > NOW())"
}

var (
	getCandidatesSQL = `
		SELECT id, external_id, source, type, title, description, short_desc,
			organization, url, image_url, target_audience, bairros,
			modalidade, status, tags, source_data,
			COALESCE(theme_slug, ''), COALESCE(subtheme_slug, ''),
			valid_from, valid_until, source_updated_at, created_at, updated_at
		FROM catalog_items
		WHERE status = 'active'
		  AND deleted_at IS NULL
		  AND (cardinality($1::text[]) = 0 OR type = ANY($1::item_type[]))
		  AND ` + inForceSQL("") + `
		ORDER BY created_at DESC
		LIMIT $2
	`

	getPublicByIDSQL = `
		SELECT id, external_id, source, type, title, description, short_desc,
			organization, url, image_url, target_audience, bairros,
			modalidade, status, tags, source_data,
			COALESCE(theme_slug, ''), COALESCE(subtheme_slug, ''),
			valid_from, valid_until, source_updated_at, created_at, updated_at
		FROM catalog_items
		WHERE id = $1
		  AND status = 'active'
		  AND deleted_at IS NULL
		  AND ` + inForceSQL("") + `
	`
)

type rowScanner interface {
	Scan(dest ...any) error
}

func scanCatalogItem(row rowScanner) (*models.CatalogItem, error) {
	var item models.CatalogItem
	var source, itemType, status string
	err := row.Scan(
		&item.ID, &item.ExternalID, &source, &itemType,
		&item.Title, &item.Description, &item.ShortDesc,
		&item.Organization, &item.URL, &item.ImageURL,
		&item.TargetAudience, &item.Bairros,
		&item.Modalidade, &status, &item.Tags,
		&item.SourceData, &item.ThemeSlug, &item.SubthemeSlug,
		&item.ValidFrom, &item.ValidUntil,
		&item.SourceUpdatedAt, &item.CreatedAt, &item.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	item.Source = models.ItemSource(source)
	item.Type = models.ItemType(itemType)
	item.Status = models.ItemStatus(status)
	return &item, nil
}

type pgRows interface {
	Scan(dest ...any) error
}

func scanCatalogItemFromRows(rows pgRows) (*models.CatalogItem, error) {
	return scanCatalogItem(rows)
}

// RecordSyncEvent registra um evento de sincronização no banco.
// sync_events.metadata é JSONB NOT NULL e o pgx v5 envia json.RawMessage nil como
// NULL: metadata ausente vira o objeto vazio, para o INSERT não falhar.
func (r *CatalogItemRepository) RecordSyncEvent(ctx context.Context, event *models.SyncEvent) (int64, error) {
	metadata := event.Metadata
	if len(metadata) == 0 {
		metadata = json.RawMessage(`{}`)
	}
	var id int64
	err := r.db.QueryRow(ctx, `
		INSERT INTO sync_events (source, event_type, status, items_processed, items_failed, error_message, duration_ms, started_at, completed_at, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id
	`,
		string(event.Source),
		string(event.EventType),
		string(event.Status),
		event.ItemsProcessed,
		event.ItemsFailed,
		event.ErrorMessage,
		event.DurationMs,
		event.StartedAt,
		event.CompletedAt,
		metadata,
	).Scan(&id)
	return id, err
}

// UpdateSyncEvent atualiza o status de um evento de sincronização.
func (r *CatalogItemRepository) UpdateSyncEvent(ctx context.Context, id int64, status models.SyncEventStatus, processed, failed int, errMsg string, durationMs int) error {
	now := time.Now()
	_, err := r.db.Exec(ctx, `
		UPDATE sync_events
		SET status = $2, items_processed = $3, items_failed = $4,
		    error_message = $5, duration_ms = $6, completed_at = $7
		WHERE id = $1
	`, id, string(status), processed, failed, errMsg, durationMs, now)
	return err
}

// GetLastSyncEvents retorna os últimos eventos de sincronização por fonte.
func (r *CatalogItemRepository) GetLastSyncEvents(ctx context.Context) ([]*models.SyncStatus, error) {
	rows, err := r.db.Query(ctx, `
		SELECT DISTINCT ON (source)
			source, event_type, status, started_at, completed_at,
			items_processed, items_failed, error_message
		FROM sync_events
		ORDER BY source, started_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var statuses []*models.SyncStatus
	for rows.Next() {
		var s models.SyncStatus
		var source, eventType, status string
		err := rows.Scan(
			&source, &eventType, &status,
			&s.LastStartedAt, &s.LastCompletedAt,
			&s.ItemsProcessed, &s.ItemsFailed, &s.ErrorMessage,
		)
		if err != nil {
			return nil, err
		}
		s.Source = models.ItemSource(source)
		s.LastEventType = models.SyncEventType(eventType)
		s.LastStatus = models.SyncEventStatus(status)
		statuses = append(statuses, &s)
	}
	return statuses, rows.Err()
}

// GetSalesForceCursor retorna o cursor de sincronização do SalesForce, ou
// (nil, nil) quando ainda não existe cursor para o objectType.
func (r *CatalogItemRepository) GetSalesForceCursor(ctx context.Context, objectType string) (*models.SalesForceSyncCursor, error) {
	row := r.db.QueryRow(ctx, `
		SELECT id, object_type, last_sync_at, last_delta_token, last_full_at, updated_at
		FROM salesforce_sync_cursor
		WHERE object_type = $1
	`, objectType)

	var cursor models.SalesForceSyncCursor
	err := row.Scan(&cursor.ID, &cursor.ObjectType, &cursor.LastSyncAt, &cursor.LastDeltaToken, &cursor.LastFullAt, &cursor.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cursor, nil
}

// UpsertSalesForceCursor salva ou atualiza o cursor de sincronização. lastFullAt
// só é gravado quando não é nil (full sync concluído); um delta passa nil e
// preserva o last_full_at já registrado.
func (r *CatalogItemRepository) UpsertSalesForceCursor(ctx context.Context, objectType string, lastSyncAt time.Time, deltaToken string, lastFullAt *time.Time) error {
	_, err := r.db.Exec(ctx, `
		INSERT INTO salesforce_sync_cursor (object_type, last_sync_at, last_delta_token, last_full_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (object_type) DO UPDATE SET
			last_sync_at = EXCLUDED.last_sync_at,
			last_delta_token = EXCLUDED.last_delta_token,
			last_full_at = COALESCE(EXCLUDED.last_full_at, salesforce_sync_cursor.last_full_at),
			updated_at = NOW()
	`, objectType, lastSyncAt, deltaToken, lastFullAt)
	return err
}
