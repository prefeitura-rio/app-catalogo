# CLAUDE.md — app-catalogo

Busca global e recomendação inteligente da Prefeitura Rio. Discovery layer unificada que indexa serviços públicos (Carta de Serviços via SalesForce), cursos, vagas de emprego e oportunidades MEI.

## Stack

- **Go 1.24+** com Gin (HTTP), pgx/v5 (PostgreSQL sem ORM), zerolog (logs), Viper (config)
- **PostgreSQL 16** + extensões `pgvector`, `pg_trgm`, `unaccent` — busca FTS + vetores semânticos
- **Redis** — cache L2 (search results, perfis, clusters)
- **OpenTelemetry** → SigNoz | Prometheus
- **just** como task runner | **Nix** para ambiente reproduzível | **Docker** + **Kubernetes**

## Estrutura

```
cmd/
  api/main.go        ← servidor HTTP (porta 8080)
  worker/main.go     ← workers de sync (SalesForce, app-go-api, perfil cidadão)
  migrate/main.go    ← goose migrations
internal/
  config/            ← Viper singleton (padrão app-go-api)
  api/               ← router, middleware, handlers
  services/          ← search, recommendation, citizen_profile, salesforce_sync
  repository/        ← catalog_item, citizen_profile, search (pgx/v5 direto)
  models/            ← catalog_item, citizen_profile, recommendation, search
  clients/           ← rmi, appgoapi, salesforce (HTTP clients)
  workers/           ← salesforce, appgoapi, citizen_profile
  cache/             ← Redis TTL cache genérico
  db/                ← pool pgx/v5
  observability/     ← OTel tracing + Prometheus metrics
db/migrations/       ← goose SQL migrations (.up.sql / .down.sql)
k8s/
  staging/           ← Deployment + KEDA + Service
  prod/              ← idem
```

## Fontes de Dados

| Fonte | Entidades | Estratégia |
|-------|-----------|-----------|
| SalesForce | Carta de Serviços | Delta 15min + full periódico (`SALESFORCE_FULL_SYNC_INTERVAL` após o último full, persistido em `salesforce_sync_cursor.last_full_at`; padrão 24h; startup roda full só se vencido) + webhooks HMAC |
| app-go-api | Cursos, Vagas, MEI | Polling HTTP 30min |
| app-rmi | Perfil do cidadão | Demand-driven + background refresh |

O Typesense (fonte temporária da Carta) foi desligado e removido; as linhas `source = 'typesense'` antigas ficam no banco, inativas e fora da busca.

## Autenticação

O JWT chega em `X-Auth-Request-Token`, que pode vir direto do cliente: **o serviço verifica o token** (assinatura via JWKS do Keycloak, `iss`, `exp`, `iat`, `azp`) antes de criar identidade ou papel, e falha fechada (401) quando o token é inválido ou o verificador não está configurado. Emissor e JWKS em `AUTH_JWT_ISSUER`/`AUTH_JWKS_URL` (padrão derivado de `KEYCLOAK_URL`/`KEYCLOAK_REALM`); clients aceitos (`azp`) em `AUTH_JWT_AUTHORIZED_PARTIES` (padrão `superapp`; lista vazia = nenhum token aceito). Nunca volte a confiar no header sem verificar. `preferred_username` = CPF do cidadão.

CPF **nunca** persiste em texto — apenas `cpf_hash` (SHA-256 + salt via `CPF_HASH_SALT`).

## API

```
GET  /api/v1/search          ← busca autenticada (ranking por perfil)
GET  /api/public/search      ← busca pública (ranking por popularidade)
GET  /api/v1/recommendations
GET  /api/public/recommendations
GET  /api/v1/catalog/:id
GET  /api/public/catalog/:id
GET  /api/v1/admin/sync/status
POST /api/webhooks/salesforce ← HMAC-SHA256 auth própria
GET  /health | /ready
GET  /metrics                 ← porta própria (API: METRICS_PORT 9092; worker: WORKER_METRICS_PORT 9091), fora do gateway
```

## Comandos

```bash
just up       # infra local (postgres + redis)
just migrate  # rodar migrations
just dev      # servidor em dev mode
just fmt      # formatar
just lint     # linting
just build    # compilar binários
just test     # testes
```

## Migrations

Usar goose. Cada migration: `db/migrations/NNNNNN_nome.up.sql` + `db/migrations/NNNNNN_nome.down.sql`.

```bash
just migrate-create nome_da_migration
```

## Princípios

- Sem GORM — queries SQL diretas com pgx/v5 (scoring/ranking requer SQL complexo)
- Sem mocking de API — erros reais, não stubs
- CPF hash-only — `SHA-256(CPF + CPF_HASH_SALT)` antes de qualquer persistência
- Webhook SalesForce: validar HMAC-SHA256 antes de processar qualquer payload

## Branch Strategy

```
feat/* ou fix/* → PR para main → merge em main → deploy automático para staging
GitHub Release  → deploy para produção
```

- Sempre criar branches a partir de **main**
- PR direto para `main` (não há branch `staging`)
- Merge em `main` dispara `deploy-staging.yaml` automaticamente
- Nunca commitar direto em `main` — PRs obrigatórios
