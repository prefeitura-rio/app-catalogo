// Package datasource define a interface para integração de fontes de dados no catálogo.
//
// Para adicionar uma nova fonte de dados:
//  1. Crie um arquivo em internal/datasource/<nome>.go
//  2. Implemente a interface DataSource
//  3. Registre a fonte no cmd/worker/main.go com manager.Register(...)
//
// Exemplo mínimo:
//
//	type MinhaFonte struct { ... }
//
//	func (f *MinhaFonte) Name() string                 { return "minha-fonte" }
//	func (f *MinhaFonte) Source() models.ItemSource    { return models.ItemSource("minha-fonte") }
//	func (f *MinhaFonte) SyncInterval() time.Duration  { return 30 * time.Minute }
//	func (f *MinhaFonte) Sync(ctx context.Context) error { ... }
package datasource

import (
	"context"
	"time"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
)

// DataSource é a interface que toda fonte de dados deve implementar.
type DataSource interface {
	// Name retorna o identificador legível da fonte (ex: "salesforce", "app-go-api").
	Name() string

	// Source retorna o enum item_source correspondente.
	Source() models.ItemSource

	// SyncInterval define com que frequência a sincronização periódica ocorre.
	SyncInterval() time.Duration

	// Sync executa a sincronização. Deve ser incremental (delta) por padrão;
	// na primeira execução (sem cursor), deve executar full sync automaticamente.
	Sync(ctx context.Context) error
}

// FullSyncer é implementada pelas fontes cuja sincronização completa difere da
// incremental (Sync). O Manager a usa quando uma sync manual pede o modo full.
type FullSyncer interface {
	// FullSync reprocessa todos os itens da fonte, ignorando o cursor incremental.
	FullSync(ctx context.Context) error
}

// PeriodicFullSyncer é FullSyncer com intervalo próprio de full sync agendado
// no worker. FullSyncInterval <= 0 desliga o full agendado (só delta e sync manual).
//
// O prazo do próximo full é LastFullSyncAt + FullSyncInterval. LastFullSyncAt
// precisa vir de armazenamento durável (não de memória do processo), para a
// cadência sobreviver a restarts e contar também os fulls manuais.
type PeriodicFullSyncer interface {
	FullSyncer
	FullSyncInterval() time.Duration

	// LastFullSyncAt devolve o horário do último full sync bem-sucedido; o zero
	// time significa que nenhum full foi registrado (o full é devido já).
	LastFullSyncAt(ctx context.Context) (time.Time, error)
}

// FullSyncRetrier é implementada, opcionalmente, pela fonte que quer escolher a
// espera antes de repetir um full agendado que falhou. Sem ela (ou com valor
// <= 0), vale DefaultFullSyncRetryInterval.
type FullSyncRetrier interface {
	FullSyncRetryInterval() time.Duration
}
