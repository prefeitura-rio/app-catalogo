package datasource

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
)

// DefaultFullSyncRetryInterval é a espera padrão antes de tentar de novo um full
// sync agendado que falhou (limitada ao próprio intervalo do full). Sem ela, um
// full que falha seria repetido a cada tick do delta; com ela, o delta segue
// rodando nos ticks intermediários. Configurável em SALESFORCE_FULL_SYNC_RETRY_INTERVAL.
const DefaultFullSyncRetryInterval = time.Hour

// fullSchedule decide quando o full sync agendado de uma fonte é devido.
//
// O prazo é LastFullSyncAt + intervalo, com LastFullSyncAt lido da fonte (banco)
// a cada decisão: assim a cadência de 24h sobrevive a restarts e conta também
// fulls manuais e os que o próprio delta dispara (cursor ausente, versão do
// mapeamento nova). O único estado em memória é holdUntil, uma espera mínima
// depois de cada tentativa, que evita repetir o full em loop quando ele falha ou
// quando a gravação do last_full_at não persistiu.
type fullSchedule struct {
	name      string
	src       PeriodicFullSyncer
	every     time.Duration
	retry     time.Duration // espera após falha, já limitada a every
	holdUntil time.Time
}

// newFullSchedule devolve nil quando a fonte não tem full agendado.
func newFullSchedule(s DataSource) *fullSchedule {
	pfs, ok := s.(PeriodicFullSyncer)
	if !ok {
		return nil
	}
	every := pfs.FullSyncInterval()
	if every <= 0 {
		return nil
	}
	retry := DefaultFullSyncRetryInterval
	if fr, ok := s.(FullSyncRetrier); ok {
		if d := fr.FullSyncRetryInterval(); d > 0 {
			retry = d
		}
	}
	return &fullSchedule{name: s.Name(), src: pfs, every: every, retry: min(retry, every)}
}

// due informa se o full agendado já venceu e devolve o horário do último full
// registrado (zero = nunca). Falha ao ler o last_full_at não dispara full: o
// delta provavelmente também falha, e o próximo tick decide de novo.
func (f *fullSchedule) due(ctx context.Context, now time.Time) (bool, time.Time) {
	if now.Before(f.holdUntil) {
		return false, time.Time{}
	}
	last, err := f.src.LastFullSyncAt(ctx)
	if err != nil {
		log.Warn().Err(err).Str("source", f.name).
			Msg("datasource: falha ao ler last_full_at; full agendado adiado para o próximo tick")
		return false, time.Time{}
	}
	if last.IsZero() {
		return true, last
	}
	return !now.Before(last.Add(f.every)), last
}

// finish registra o desfecho de uma tentativa de full. Sucesso: nada mais é
// devido por um intervalo inteiro (o last_full_at gravado pela sync diz o mesmo,
// com diferença de milissegundos). Falha: nova tentativa depois de
// min(espera de retry, intervalo).
func (f *fullSchedule) finish(err error, now time.Time) {
	if err == nil {
		f.holdUntil = now.Add(f.every)
		return
	}
	f.holdUntil = now.Add(f.retry)
	log.Warn().Str("source", f.name).Dur("retry_in", f.retry).
		Msg("datasource: full sync agendado falhou; nova tentativa depois da espera, delta segue nos ticks")
}
