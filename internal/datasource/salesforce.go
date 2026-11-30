package datasource

import (
	"context"
	"time"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
	"github.com/prefeitura-rio/app-catalogo/internal/services"
)

// SalesForceDataSource adapta o SalesForceSyncService (Carta CloudHub) para DataSource.
type SalesForceDataSource struct {
	syncSvc           *services.SalesForceSyncService
	syncInterval      time.Duration
	fullSyncInterval  time.Duration
	fullRetryInterval time.Duration
}

func NewSalesForceDataSource(
	syncSvc *services.SalesForceSyncService,
	syncInterval time.Duration,
	fullSyncInterval time.Duration,
	fullRetryInterval time.Duration,
) *SalesForceDataSource {
	return &SalesForceDataSource{
		syncSvc:           syncSvc,
		syncInterval:      syncInterval,
		fullSyncInterval:  fullSyncInterval,
		fullRetryInterval: fullRetryInterval,
	}
}

func (s *SalesForceDataSource) Name() string                { return "salesforce" }
func (s *SalesForceDataSource) Source() models.ItemSource   { return models.SourceSalesForce }
func (s *SalesForceDataSource) SyncInterval() time.Duration { return s.syncInterval }

// FullSyncInterval define o ciclo do full sync agendado (SALESFORCE_FULL_SYNC_INTERVAL).
func (s *SalesForceDataSource) FullSyncInterval() time.Duration { return s.fullSyncInterval }

// FullSyncRetryInterval é a espera após um full agendado falhar
// (SALESFORCE_FULL_SYNC_RETRY_INTERVAL).
func (s *SalesForceDataSource) FullSyncRetryInterval() time.Duration { return s.fullRetryInterval }

// LastFullSyncAt lê do cursor persistido o último full sync bem-sucedido da Carta.
func (s *SalesForceDataSource) LastFullSyncAt(ctx context.Context) (time.Time, error) {
	return s.syncSvc.LastFullSyncAt(ctx)
}

func (s *SalesForceDataSource) Sync(ctx context.Context) error {
	return s.syncSvc.DeltaSync(ctx)
}

// FullSync reprocessa a Carta inteira (detalhe de todos os serviços), ignorando o cursor.
func (s *SalesForceDataSource) FullSync(ctx context.Context) error {
	return s.syncSvc.FullSync(ctx)
}
