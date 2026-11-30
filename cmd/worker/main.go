package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/prefeitura-rio/app-catalogo/internal/clients"
	"github.com/prefeitura-rio/app-catalogo/internal/config"
	"github.com/prefeitura-rio/app-catalogo/internal/datasource"
	"github.com/prefeitura-rio/app-catalogo/internal/db"
	"github.com/prefeitura-rio/app-catalogo/internal/observability"
	"github.com/prefeitura-rio/app-catalogo/internal/repository"
	"github.com/prefeitura-rio/app-catalogo/internal/safego"
	"github.com/prefeitura-rio/app-catalogo/internal/services"
)

func main() {
	cfg, err := config.Get()
	if err != nil {
		fmt.Fprintf(os.Stderr, "falha ao carregar configurações: %v\n", err)
		os.Exit(1)
	}

	level, err := zerolog.ParseLevel(cfg.App.LogLevel)
	if err != nil {
		level = zerolog.InfoLevel
	}
	zerolog.SetGlobalLevel(level)
	if cfg.App.IsDevelopment() {
		log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := db.Connect(ctx, db.PoolConfig{
		Host:         cfg.Database.Host,
		Port:         cfg.Database.Port,
		User:         cfg.Database.User,
		Password:     cfg.Database.Password,
		Name:         cfg.Database.Name,
		SSLMode:      cfg.Database.SSLMode,
		Timezone:     cfg.Database.Timezone,
		MaxOpenConns: cfg.Database.MaxOpenConns,
		MinConns:     cfg.Database.MinConns,
	}); err != nil {
		log.Fatal().Err(err).Msg("falha ao conectar ao banco de dados")
	}
	defer db.Close()

	itemRepo := repository.NewCatalogItemRepository(db.Pool)

	// -------------------------------------------------------------------------
	// Registrar fontes de dados no manager
	// Para adicionar uma nova fonte: implemente datasource.DataSource e chame
	// manager.Register(...) aqui.
	// -------------------------------------------------------------------------
	manager := datasource.NewManager()

	// SalesForce — Carta de Serviços (API CloudHub)
	if cfg.SalesForce.InstanceURL != "" && cfg.SalesForce.SyncEnabled {
		cartaClient, err := clients.NewCartaServicosClient(cfg.SalesForce.InstanceURL)
		if err != nil {
			log.Fatal().Err(err).Msg("SALESFORCE_INSTANCE_URL inválida")
		}
		cartaRepo := repository.NewCartaRepository(db.Pool)
		sfSyncSvc := services.NewSalesForceSyncService(
			cartaClient,
			itemRepo,
			cartaRepo,
			cfg.SalesForce.BaseServiceURL,
			cfg.SalesForce.DetailConcurrency,
		)
		manager.Register(datasource.NewSalesForceDataSource(
			sfSyncSvc,
			cfg.SalesForce.SyncInterval,
			cfg.SalesForce.FullSyncInterval,
			cfg.SalesForce.FullSyncRetryInterval,
		))
	} else {
		log.Warn().Msg("worker: SalesForce/Carta não configurado ou desabilitado, fonte ignorada")
	}

	// app-go-api — Cursos, Vagas, MEI
	if cfg.AppGoAPI.BaseURL != "" && cfg.AppGoAPI.SyncEnabled {
		tokenManager := clients.NewKeycloakTokenManager(
			cfg.Keycloak.URL,
			cfg.Keycloak.Realm,
			cfg.Keycloak.ClientID,
			cfg.Keycloak.ClientSecret,
		)
		appGoAPIClient := clients.NewAppGoAPIClient(cfg.AppGoAPI.BaseURL, tokenManager)
		manager.Register(datasource.NewAppGoAPIDataSource(appGoAPIClient, itemRepo, cfg.AppGoAPI.SyncInterval))
	} else {
		log.Warn().Msg("worker: app-go-api não configurado ou desabilitado, fonte ignorada")
	}

	// Embedding backfill — gera vetores semânticos para itens sem embedding
	if cfg.Gemini.APIKey != "" {
		geminiClient, err := clients.NewGeminiEmbeddingClient(ctx, cfg.Gemini.APIKey)
		if err != nil {
			log.Warn().Err(err).Msg("worker: Gemini indisponível — backfill de embeddings desativado")
		} else {
			embeddingSvc := services.NewEmbeddingService(itemRepo, geminiClient)
			go runEmbeddingBackfill(ctx, cfg.Embedding.BackfillInterval, embeddingSvc.BackfillPass)
		}
	} else {
		log.Warn().Msg("worker: GOOGLE_API_KEY não configurado — backfill de embeddings desativado")
	}

	// -------------------------------------------------------------------------
	// Iniciar todos os workers
	// -------------------------------------------------------------------------
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-quit
		log.Info().Msg("worker: sinal recebido, encerrando...")
		cancel()
	}()

	// As métricas das syncs (execuções, novas tentativas, duração, último sucesso)
	// são geradas neste processo: expõe /metrics numa porta própria.
	var metricsSrv *http.Server
	if cfg.Worker.MetricsPort > 0 {
		metricsSrv = observability.NewMetricsServer(fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Worker.MetricsPort))
		go func() {
			log.Info().Str("addr", metricsSrv.Addr).Msg("worker: métricas em /metrics")
			if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error().Err(err).Msg("worker: falha no servidor de métricas")
			}
		}()
	}

	manager.Start(ctx)

	if metricsSrv != nil {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			log.Warn().Err(err).Msg("worker: erro ao encerrar servidor de métricas")
		}
		cancelShutdown()
	}
	log.Info().Msg("worker: encerrado")
}

// backfillGoroutine é o nome do backfill de embeddings em
// catalogo_goroutine_panics_total.
const backfillGoroutine = "embedding_backfill"

// runEmbeddingBackfill roda uma passagem de backfill na hora e outra a cada
// interval, até ctx ser cancelado.
func runEmbeddingBackfill(ctx context.Context, interval time.Duration, pass func(context.Context) int) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	log.Info().Dur("interval", interval).Msg("worker: iniciando backfill de embeddings")
	if n, ok := backfillPass(ctx, pass); ok {
		log.Info().Int("processed", n).Msg("worker: backfill inicial concluído")
	}
	for {
		select {
		case <-ticker.C:
			if n, ok := backfillPass(ctx, pass); ok && n > 0 {
				log.Info().Int("processed", n).Msg("worker: backfill de embeddings")
			}
		case <-ctx.Done():
			return
		}
	}
}

// backfillPass roda uma passagem. Ela processa a resposta do Gemini: um panic
// é recuperado (logado com a pilha e contado em catalogo_goroutine_panics_total)
// e devolve ok = false, sem derrubar o worker; a próxima passagem segue no
// próximo tick.
func backfillPass(ctx context.Context, pass func(context.Context) int) (n int, ok bool) {
	defer safego.Recover(backfillGoroutine, nil)
	return pass(ctx), true
}
