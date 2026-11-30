// @title           app-catalogo
// @version         1.0
// @description     Discovery layer unificada da Prefeitura do Rio de Janeiro. Indexa serviços públicos, cursos, vagas e oportunidades MEI com busca full-text e recomendação personalizada por perfil de cidadão.
// @contact.name    Prefeitura do Rio de Janeiro
// @contact.url     https://github.com/prefeitura-rio/app-catalogo
// @BasePath        /
// @securityDefinitions.apikey BearerAuth
// @in              header
// @name            Authorization
// @description     JWT do Keycloak no header X-Auth-Request-Token, verificado pelo serviço (assinatura via JWKS, emissor e expiração)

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

	"github.com/prefeitura-rio/app-catalogo/internal/api"
	"github.com/prefeitura-rio/app-catalogo/internal/api/middleware"
	"github.com/prefeitura-rio/app-catalogo/internal/cache"
	"github.com/prefeitura-rio/app-catalogo/internal/clients"
	"github.com/prefeitura-rio/app-catalogo/internal/config"
	"github.com/prefeitura-rio/app-catalogo/internal/datasource"
	"github.com/prefeitura-rio/app-catalogo/internal/db"
	"github.com/prefeitura-rio/app-catalogo/internal/models"
	"github.com/prefeitura-rio/app-catalogo/internal/observability"
	"github.com/prefeitura-rio/app-catalogo/internal/repository"
	"github.com/prefeitura-rio/app-catalogo/internal/services"
)

// webhookReprocessInterval é o intervalo entre as passadas do reprocessador de
// eventos pendentes do webhook SalesForce.
const webhookReprocessInterval = 30 * time.Second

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

	ctx := context.Background()

	if cfg.Tracing.Enabled {
		shutdown, err := observability.InitTracer(
			ctx,
			cfg.Tracing.Endpoint,
			cfg.Tracing.ServiceName,
			cfg.Tracing.ServiceVersion,
		)
		if err != nil {
			log.Fatal().Err(err).Msg("falha ao inicializar tracer")
		}
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := shutdown(shutdownCtx); err != nil {
				log.Error().Err(err).Msg("erro ao encerrar tracer")
			}
		}()
	}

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

	redisCache := cache.NewRedisCache(
		cfg.Redis.Host,
		cfg.Redis.Port,
		cfg.Redis.Password,
		cfg.Redis.DB,
		cfg.Redis.PoolSize,
		cfg.Redis.MinIdleConns,
	)
	if err := redisCache.Ping(ctx); err != nil {
		log.Warn().Err(err).Msg("redis indisponível — cache desativado (dados servidos sem cache)")
	}

	// Repositórios
	itemRepo := repository.NewCatalogItemRepository(db.Pool)
	searchRepo := repository.NewSearchRepository(db.Pool).
		WithSemanticFloors(repository.SemanticFloors{
			Query: cfg.Search.SemanticMinSimilarity,
			HyDE:  cfg.Search.HyDEMinSimilarity,
		}).
		WithSemanticObserver(func(o repository.SemanticObservation) {
			observability.ObserveSearchSemanticBestSimilarity(o.List, o.FTSMatch, o.BestSimilarity)
		})
	profileRepo := repository.NewCitizenProfileRepository(db.Pool)

	// Clients externos
	tokenManager := clients.NewKeycloakTokenManager(
		cfg.Keycloak.URL,
		cfg.Keycloak.Realm,
		cfg.Keycloak.ClientID,
		cfg.Keycloak.ClientSecret,
	)
	rmiClient := clients.NewRMIClient(cfg.RMI.BaseURL, tokenManager)
	if !rmiClient.Configured() {
		log.Warn().Msg("RMI_BASE_URL vazio — perfil do cidadão não é buscado no app-rmi (recomendação sem personalização)")
	}

	cartaClient, err := clients.NewCartaServicosClient(cfg.SalesForce.InstanceURL)
	if err != nil {
		log.Fatal().Err(err).Msg("SALESFORCE_INSTANCE_URL inválida")
	}
	cartaRepo := repository.NewCartaRepository(db.Pool)

	// Clients opcionais — busca semântica e reranking
	var geminiClient *clients.GeminiEmbeddingClient
	if cfg.Gemini.APIKey != "" {
		gc, err := clients.NewGeminiEmbeddingClient(ctx, cfg.Gemini.APIKey)
		if err != nil {
			log.Warn().Err(err).Msg("Gemini indisponível — busca semântica desativada")
		} else {
			geminiClient = gc
			log.Info().Msg("busca semântica (Gemini) ativada")
		}
	}

	var rerankerClient *clients.RerankerClient
	if cfg.Reranker.URL != "" {
		rerankerClient = clients.NewRerankerClient(cfg.Reranker.URL, cfg.Reranker.Timeout)
		log.Info().Str("url", cfg.Reranker.URL).Msg("reranker cross-encoder ativado")
	}

	// Serviços
	sfSyncSvc := services.NewSalesForceSyncService(
		cartaClient,
		itemRepo,
		cartaRepo,
		cfg.SalesForce.BaseServiceURL,
		cfg.SalesForce.DetailConcurrency,
	)
	webhookSvc := services.NewSalesForceWebhookService(
		repository.NewSalesForceWebhookRepository(db.Pool),
		sfSyncSvc,
		services.DefaultWebhookConfig,
	)
	searchSvc := services.NewSearchService(searchRepo, redisCache, cfg.Cache.SearchTTL, cfg.Cache.SearchVectorsTTL, geminiClient, rerankerClient)
	citizenSvc := services.NewCitizenProfileService(
		rmiClient,
		profileRepo,
		cfg.CPFHashSalt,
		cfg.CitizenSync.StaleThreshold,
	)
	recomSvc := services.NewRecommendationService(
		itemRepo,
		redisCache,
		models.DefaultWeights,
		cfg.Cache.RecommendationAuthenticatedTTL,
		cfg.Cache.RecommendationClusterTTL,
	)

	// Manager com fontes registradas (espelha o worker, mas sem tickers — só para TriggerSync)
	dsManager := datasource.NewManager()
	if cfg.SalesForce.InstanceURL != "" && cfg.SalesForce.SyncEnabled {
		dsManager.Register(datasource.NewSalesForceDataSource(
			sfSyncSvc,
			cfg.SalesForce.SyncInterval,
			cfg.SalesForce.FullSyncInterval,
			cfg.SalesForce.FullSyncRetryInterval,
		))
	}
	if cfg.AppGoAPI.BaseURL != "" && cfg.AppGoAPI.SyncEnabled {
		appGoAPIClient := clients.NewAppGoAPIClient(cfg.AppGoAPI.BaseURL, tokenManager)
		appGoAPIDs := datasource.NewAppGoAPIDataSource(appGoAPIClient, itemRepo, cfg.AppGoAPI.SyncInterval)
		dsManager.Register(appGoAPIDs)
	}

	var tokenVerifier middleware.TokenVerifier
	jwksVerifier, err := middleware.NewJWKSVerifier(cfg.Auth.JWTIssuer, cfg.Auth.JWKSURL, cfg.Auth.AuthorizedParties)
	if err != nil {
		log.Error().Err(err).Msg("AUTH_JWT_ISSUER/AUTH_JWKS_URL (ou KEYCLOAK_URL/KEYCLOAK_REALM) ou AUTH_JWT_AUTHORIZED_PARTIES ausentes — endpoints autenticados responderão 401")
	} else {
		tokenVerifier = jwksVerifier
		log.Info().Str("issuer", cfg.Auth.JWTIssuer).Strs("authorized_parties", cfg.Auth.AuthorizedParties).Msg("verificação de JWT via JWKS ativada")
	}
	if cfg.Heimdall.BaseURL != "" {
		log.Info().Str("heimdall", cfg.Heimdall.BaseURL).Msg("resolução de roles via Heimdall ativada")
	} else {
		log.Warn().Msg("HEIMDALL_BASE_URL vazio — papéis admin vêm do JWT (só para desenvolvimento local)")
	}

	router := api.SetupRouter(cfg, db.Pool, api.RouterDeps{
		SFSyncSvc:       sfSyncSvc,
		WebhookSvc:      webhookSvc,
		DSManager:       dsManager,
		SearchSvc:       searchSvc,
		RecomSvc:        recomSvc,
		CitizenSvc:      citizenSvc,
		ItemRepo:        itemRepo,
		CartaRepo:       cartaRepo,
		WebhookSecret:   cfg.SalesForce.WebhookSecret,
		TokenVerifier:   tokenVerifier,
		HeimdallBaseURL: cfg.Heimdall.BaseURL,
	})

	// Reprocessador dos eventos do webhook SalesForce que falharam ou ficaram
	// sem dono (pod reiniciado). Seguro com várias réplicas (FOR UPDATE SKIP LOCKED).
	webhookCtx, stopWebhook := context.WithCancel(ctx)
	defer stopWebhook()
	if cfg.SalesForce.WebhookSecret != "" {
		go webhookSvc.Run(webhookCtx, webhookReprocessInterval)
	}

	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Info().Str("addr", addr).Msg("servidor iniciado")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("falha no servidor HTTP")
		}
	}()

	// Métricas da API (busca, recomendação, webhook, circuit breakers HTTP, syncs
	// manuais) numa porta própria, fora do Service que o gateway expõe.
	var metricsSrv *http.Server
	if cfg.Server.MetricsPort > 0 {
		metricsSrv = observability.NewMetricsServer(fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.MetricsPort))
		go func() {
			log.Info().Str("addr", metricsSrv.Addr).Msg("métricas em /metrics")
			if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error().Err(err).Msg("falha no servidor de métricas")
			}
		}()
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Info().Msg("encerrando servidor...")
	stopWebhook()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if metricsSrv != nil {
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			log.Warn().Err(err).Msg("erro ao encerrar servidor de métricas")
		}
	}
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Fatal().Err(err).Msg("encerramento forçado")
	}
	log.Info().Msg("servidor encerrado")
}
