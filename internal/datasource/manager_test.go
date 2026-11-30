package datasource

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/prefeitura-rio/app-catalogo/internal/models"
	"github.com/prefeitura-rio/app-catalogo/internal/observability"
	"github.com/prefeitura-rio/app-catalogo/internal/safego"
)

type stubSource struct {
	name      string
	callCount atomic.Int32
}

func (s *stubSource) Name() string                { return s.name }
func (s *stubSource) Source() models.ItemSource   { return models.ItemSource(s.name) }
func (s *stubSource) SyncInterval() time.Duration { return time.Hour } // ticker longo: não dispara em teste
func (s *stubSource) Sync(_ context.Context) error {
	s.callCount.Add(1)
	return nil
}

func TestManager_Register_And_TriggerAll(t *testing.T) {
	m := NewManager()
	s1 := &stubSource{name: "source-a"}
	s2 := &stubSource{name: "source-b"}

	m.Register(s1)
	m.Register(s2)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	m.TriggerAll(ctx)

	// Aguardar as goroutines concluírem
	time.Sleep(100 * time.Millisecond)

	if s1.callCount.Load() != 1 {
		t.Errorf("source-a: esperava 1 chamada, got %d", s1.callCount.Load())
	}
	if s2.callCount.Load() != 1 {
		t.Errorf("source-b: esperava 1 chamada, got %d", s2.callCount.Load())
	}
}

func TestManager_TriggerSync_ByName(t *testing.T) {
	m := NewManager()
	s1 := &stubSource{name: "salesforce"}
	s2 := &stubSource{name: "app-go-api"}

	m.Register(s1)
	m.Register(s2)

	ctx := context.Background()

	found := m.TriggerSync(ctx, "salesforce")
	if !found {
		t.Fatal("TriggerSync deveria retornar true para 'salesforce'")
	}

	notFound := m.TriggerSync(ctx, "inexistente")
	if notFound {
		t.Fatal("TriggerSync deveria retornar false para fonte inexistente")
	}

	time.Sleep(50 * time.Millisecond)
	if s1.callCount.Load() != 1 {
		t.Errorf("salesforce: esperava 1 chamada, got %d", s1.callCount.Load())
	}
	if s2.callCount.Load() != 0 {
		t.Errorf("app-go-api: não deveria ter sido chamado, got %d", s2.callCount.Load())
	}
}

// fullStubSource tem sync completa distinta da incremental (como a Carta).
type fullStubSource struct {
	stubSource
	fullCount atomic.Int32
}

func (s *fullStubSource) FullSync(_ context.Context) error {
	s.fullCount.Add(1)
	return nil
}

// waitCalled espera a primeira chamada registrada em c (ou 2 s).
func waitCalled(c *atomic.Int32) {
	deadline := time.Now().Add(2 * time.Second)
	for c.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

func TestParseSyncMode(t *testing.T) {
	cases := map[string]SyncMode{"": SyncModeDelta, "delta": SyncModeDelta, "full": SyncModeFull}
	for in, want := range cases {
		got, err := ParseSyncMode(in)
		if err != nil || got != want {
			t.Errorf("ParseSyncMode(%q) = %q, %v; esperado %q", in, got, err, want)
		}
	}
	for _, in := range []string{"FULL", "full ", "all", "1", "'; drop table x"} {
		if _, err := ParseSyncMode(in); err == nil {
			t.Errorf("ParseSyncMode(%q) deveria falhar", in)
		}
	}
}

func TestManager_TriggerSyncMode_FullCallsFullSync(t *testing.T) {
	m := NewManager()
	carta := &fullStubSource{stubSource: stubSource{name: "salesforce"}}
	other := &stubSource{name: "app-go-api"}
	m.Register(carta)
	m.Register(other)

	if !m.TriggerSyncMode(context.Background(), "salesforce", SyncModeFull) {
		t.Fatal("TriggerSyncMode deveria encontrar 'salesforce'")
	}
	waitCalled(&carta.fullCount)
	time.Sleep(50 * time.Millisecond)

	if carta.fullCount.Load() != 1 {
		t.Errorf("FullSync: esperava 1 chamada, got %d", carta.fullCount.Load())
	}
	if carta.callCount.Load() != 0 {
		t.Errorf("Sync incremental não deveria rodar no modo full, got %d", carta.callCount.Load())
	}
	if other.callCount.Load() != 0 {
		t.Errorf("app-go-api não deveria ter sido chamada, got %d", other.callCount.Load())
	}
}

func TestManager_TriggerAllMode_FullFallsBackToSync(t *testing.T) {
	m := NewManager()
	carta := &fullStubSource{stubSource: stubSource{name: "salesforce"}}
	other := &stubSource{name: "app-go-api"}
	m.Register(carta)
	m.Register(other)

	m.TriggerAllMode(context.Background(), SyncModeFull)
	waitCalled(&carta.fullCount)
	waitCalled(&other.callCount)

	if carta.fullCount.Load() != 1 || carta.callCount.Load() != 0 {
		t.Errorf("salesforce: full=%d sync=%d; esperado full=1 sync=0", carta.fullCount.Load(), carta.callCount.Load())
	}
	// Fonte sem FullSyncer roda a sync normal.
	if other.callCount.Load() != 1 {
		t.Errorf("app-go-api: esperava 1 sync normal, got %d", other.callCount.Load())
	}
}

func TestManager_TriggerSync_DeltaKeepsSync(t *testing.T) {
	m := NewManager()
	carta := &fullStubSource{stubSource: stubSource{name: "salesforce"}}
	m.Register(carta)

	m.TriggerSync(context.Background(), "salesforce")
	waitCalled(&carta.callCount)
	time.Sleep(50 * time.Millisecond)

	if carta.callCount.Load() != 1 || carta.fullCount.Load() != 0 {
		t.Errorf("modo delta: sync=%d full=%d; esperado sync=1 full=0", carta.callCount.Load(), carta.fullCount.Load())
	}
}

// periodicFullStubSource simula uma fonte com full agendado e last_full_at
// persistido: FullSync bem-sucedido grava o horário (como o SalesForceSyncService)
// e LastFullSyncAt o devolve. events registra a ordem de Sync ("delta") e FullSync ("full").
type periodicFullStubSource struct {
	fullStubSource
	deltaInterval time.Duration
	fullInterval  time.Duration

	lastFullNano atomic.Int64 // 0 = nenhum full registrado
	failFull     atomic.Bool
	lastFullErr  atomic.Bool

	mu     sync.Mutex
	events []string
}

func (s *periodicFullStubSource) SyncInterval() time.Duration {
	if s.deltaInterval > 0 {
		return s.deltaInterval
	}
	return time.Hour
}
func (s *periodicFullStubSource) FullSyncInterval() time.Duration { return s.fullInterval }

func (s *periodicFullStubSource) setLastFull(t time.Time) { s.lastFullNano.Store(t.UnixNano()) }

func (s *periodicFullStubSource) LastFullSyncAt(_ context.Context) (time.Time, error) {
	if s.lastFullErr.Load() {
		return time.Time{}, errors.New("banco indisponível")
	}
	n := s.lastFullNano.Load()
	if n == 0 {
		return time.Time{}, nil
	}
	return time.Unix(0, n), nil
}

func (s *periodicFullStubSource) record(ev string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
}

func (s *periodicFullStubSource) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.events...)
}

func (s *periodicFullStubSource) Sync(ctx context.Context) error {
	s.record("delta")
	return s.fullStubSource.Sync(ctx)
}

func (s *periodicFullStubSource) FullSync(_ context.Context) error {
	s.record("full")
	s.fullCount.Add(1)
	if s.failFull.Load() {
		return errors.New("full falhou")
	}
	s.setLastFull(time.Now())
	return nil
}

// retryStubSource acrescenta FullSyncRetrier ao periodicFullStubSource.
type retryStubSource struct {
	*periodicFullStubSource
	retryEvery time.Duration
}

func (s *retryStubSource) FullSyncRetryInterval() time.Duration { return s.retryEvery }

func count(events []string, ev string) int {
	n := 0
	for _, e := range events {
		if e == ev {
			n++
		}
	}
	return n
}

// runFor roda o Manager até d e devolve quando todas as goroutines terminam.
func runFor(m *Manager, d time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	m.Start(ctx)
}

func newPeriodicFullStub(delta, full time.Duration) *periodicFullStubSource {
	return &periodicFullStubSource{
		fullStubSource: fullStubSource{stubSource: stubSource{name: "salesforce"}},
		deltaInterval:  delta,
		fullInterval:   full,
	}
}

// Sem full registrado: o startup roda full (no lugar do delta) e, passado o
// intervalo desde o last_full_at, o ciclo periódico roda outro; entre os dois o
// delta segue rodando.
func TestManager_Start_PeriodicFullSync(t *testing.T) {
	m := NewManager()
	src := newPeriodicFullStub(20*time.Millisecond, 70*time.Millisecond)
	m.Register(src)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { m.Start(ctx); close(done) }()

	deadline := time.Now().Add(2 * time.Second)
	for src.fullCount.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	ev := src.snapshot()
	if ev[0] != "full" {
		t.Fatalf("o startup deveria rodar full no lugar do delta, eventos=%v", ev)
	}
	if count(ev, "full") < 2 {
		t.Fatalf("esperava FullSync periódico depois do inicial, eventos=%v", ev)
	}
	if ev[1] != "delta" {
		t.Fatalf("o delta deveria rodar entre os fulls (full ainda não vencido), eventos=%v", ev)
	}
}

// Full recente (dentro do intervalo): o startup roda só o delta e nenhum tick
// antecipa o full. O intervalo é longo, mas o teste não espera por ele: o que
// decide é o last_full_at persistido.
func TestManager_Start_RecentFullSkipsFullAtStartup(t *testing.T) {
	m := NewManager()
	src := newPeriodicFullStub(10*time.Millisecond, 24*time.Hour)
	src.setLastFull(time.Now().Add(-time.Hour))
	m.Register(src)

	runFor(m, 120*time.Millisecond)

	ev := src.snapshot()
	if count(ev, "full") != 0 {
		t.Fatalf("full dentro do intervalo não deveria rodar, eventos=%v", ev)
	}
	if len(ev) < 2 || ev[0] != "delta" {
		t.Fatalf("esperava delta inicial e periódicos, eventos=%v", ev)
	}
}

// Full vencido há mais que o intervalo: um único full no startup (sem delta
// inicial) e depois só deltas, porque o full gravou o novo last_full_at.
func TestManager_Start_StaleFullRunsOnceAtStartup(t *testing.T) {
	m := NewManager()
	src := newPeriodicFullStub(10*time.Millisecond, 24*time.Hour)
	src.setLastFull(time.Now().Add(-25 * time.Hour))
	m.Register(src)

	runFor(m, 120*time.Millisecond)

	ev := src.snapshot()
	if ev[0] != "full" || count(ev, "full") != 1 {
		t.Fatalf("esperava exatamente 1 full, no startup, eventos=%v", ev)
	}
	if count(ev, "delta") < 1 {
		t.Fatalf("esperava deltas depois do full inicial, eventos=%v", ev)
	}
}

// Full que falha não é repetido a cada tick: o delta segue rodando e o full só
// volta depois da espera (DefaultFullSyncRetryInterval, limitada ao intervalo).
func TestManager_Start_FailedFullIsNotRetriedEveryTick(t *testing.T) {
	m := NewManager(WithRetryPolicy(RetryPolicy{MaxAttempts: 1}))
	src := newPeriodicFullStub(10*time.Millisecond, 24*time.Hour)
	src.failFull.Store(true)
	m.Register(src)

	runFor(m, 120*time.Millisecond)

	ev := src.snapshot()
	if count(ev, "full") != 1 {
		t.Fatalf("esperava 1 tentativa de full (a espera de nova tentativa segura as demais), eventos=%v", ev)
	}
	if count(ev, "delta") < 1 {
		t.Fatalf("o delta deveria seguir rodando com o full em falha, eventos=%v", ev)
	}
}

// Falha ao ler o last_full_at não dispara full: roda o delta e tenta de novo no tick seguinte.
func TestManager_Start_LastFullReadErrorFallsBackToDelta(t *testing.T) {
	m := NewManager()
	src := newPeriodicFullStub(10*time.Millisecond, 24*time.Hour)
	src.lastFullErr.Store(true)
	m.Register(src)

	runFor(m, 80*time.Millisecond)

	ev := src.snapshot()
	if count(ev, "full") != 0 || count(ev, "delta") < 1 {
		t.Fatalf("esperava só delta, eventos=%v", ev)
	}
}

func TestManager_Start_FullSyncIntervalZeroSkipsFull(t *testing.T) {
	m := NewManager()
	src := newPeriodicFullStub(20*time.Millisecond, 0)
	m.Register(src)

	runFor(m, 80*time.Millisecond)

	ev := src.snapshot()
	if count(ev, "full") != 0 {
		t.Fatalf("full interval 0 não deveria disparar FullSync, eventos=%v", ev)
	}
	if count(ev, "delta") < 1 {
		t.Fatalf("sync inicial delta esperada ≥1, eventos=%v", ev)
	}
}

// fullSchedule recebe o relógio como argumento: o prazo é testado sem esperar.
func TestFullSchedule_DueAndFinish(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	const every = 24 * time.Hour

	t.Run("sem histórico é devido", func(t *testing.T) {
		src := newPeriodicFullStub(time.Minute, every)
		f := newFullSchedule(src)
		if due, last := f.due(ctx, base); !due || !last.IsZero() {
			t.Fatalf("due=%v last=%v", due, last)
		}
	})

	t.Run("prazo é last_full_at + intervalo", func(t *testing.T) {
		src := newPeriodicFullStub(time.Minute, every)
		src.setLastFull(base)
		f := newFullSchedule(src)
		for _, c := range []struct {
			at   time.Duration
			want bool
		}{{every - time.Nanosecond, false}, {every, true}, {every + time.Hour, true}} {
			if due, _ := f.due(ctx, base.Add(c.at)); due != c.want {
				t.Errorf("due em +%v = %v; esperado %v", c.at, due, c.want)
			}
		}
	})

	t.Run("falha segura por min(1h, intervalo)", func(t *testing.T) {
		src := newPeriodicFullStub(time.Minute, every)
		f := newFullSchedule(src)
		f.finish(errors.New("falhou"), base)
		if due, _ := f.due(ctx, base.Add(DefaultFullSyncRetryInterval-time.Second)); due {
			t.Error("não deveria ser devido durante a espera")
		}
		if due, _ := f.due(ctx, base.Add(DefaultFullSyncRetryInterval)); !due {
			t.Error("deveria ser devido depois da espera (last_full_at não avançou)")
		}

		short := newFullSchedule(newPeriodicFullStub(time.Minute, 12*time.Minute))
		short.finish(errors.New("falhou"), base)
		if !short.holdUntil.Equal(base.Add(12 * time.Minute)) {
			t.Errorf("holdUntil = %v; esperado limitado ao intervalo (12m)", short.holdUntil.Sub(base))
		}
	})

	t.Run("espera de retry configurável pela fonte", func(t *testing.T) {
		src := &retryStubSource{periodicFullStubSource: newPeriodicFullStub(time.Minute, every)}
		cases := []struct {
			name string
			cfg  time.Duration
			want time.Duration
		}{
			{"configurada", 10 * time.Minute, 10 * time.Minute},
			{"zero usa o padrão", 0, DefaultFullSyncRetryInterval},
			{"negativa usa o padrão", -time.Second, DefaultFullSyncRetryInterval},
			{"maior que o intervalo é limitada a ele", 48 * time.Hour, every},
		}
		for _, c := range cases {
			src.retryEvery = c.cfg
			f := newFullSchedule(src)
			f.finish(errors.New("falhou"), base)
			if got := f.holdUntil.Sub(base); got != c.want {
				t.Errorf("%s: espera = %v; esperado %v", c.name, got, c.want)
			}
		}
		// Fonte sem FullSyncRetrier usa o padrão.
		f := newFullSchedule(newPeriodicFullStub(time.Minute, every))
		f.finish(errors.New("falhou"), base)
		if got := f.holdUntil.Sub(base); got != DefaultFullSyncRetryInterval {
			t.Errorf("sem FullSyncRetrier: espera = %v; esperado %v", got, DefaultFullSyncRetryInterval)
		}
	})

	t.Run("sucesso segura por um intervalo mesmo se o last_full_at não persistiu", func(t *testing.T) {
		src := newPeriodicFullStub(time.Minute, every) // sem histórico: o banco diria "devido"
		f := newFullSchedule(src)
		f.finish(nil, base)
		if due, _ := f.due(ctx, base.Add(every-time.Second)); due {
			t.Error("não deveria repetir o full dentro do intervalo")
		}
	})

	t.Run("fonte sem full agendado", func(t *testing.T) {
		if newFullSchedule(&stubSource{name: "x"}) != nil {
			t.Error("fonte sem PeriodicFullSyncer deveria dar nil")
		}
		if newFullSchedule(newPeriodicFullStub(time.Minute, 0)) != nil {
			t.Error("intervalo 0 deveria dar nil")
		}
	})
}

func TestManager_Start_InitialSync(t *testing.T) {
	m := NewManager()
	s := &stubSource{name: "test"}
	m.Register(s)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	// Start bloqueia até ctx cancelar
	m.Start(ctx)

	// Deve ter feito pelo menos 1 sync (a inicial)
	if s.callCount.Load() < 1 {
		t.Errorf("esperava pelo menos 1 sync inicial, got %d", s.callCount.Load())
	}
}

// flakySource falha nas primeiras failures chamadas e depois funciona.
type flakySource struct {
	name      string
	failures  int32
	callCount atomic.Int32
}

func (s *flakySource) Name() string                { return s.name }
func (s *flakySource) Source() models.ItemSource   { return models.ItemSource(s.name) }
func (s *flakySource) SyncInterval() time.Duration { return time.Hour }
func (s *flakySource) Sync(_ context.Context) error {
	if n := s.callCount.Add(1); n <= s.failures {
		return fmt.Errorf("falha transitória %d", n)
	}
	return nil
}

var fastRetry = RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: 4 * time.Millisecond}

func TestManager_SyncWithRetry_RecoversAfterTransientFailures(t *testing.T) {
	src := &flakySource{name: "flaky-recovers", failures: 2}
	m := NewManager(WithRetryPolicy(fastRetry))

	before := time.Now().Unix()
	if err := m.syncWithRetry(context.Background(), src, triggerPeriodic); err != nil {
		t.Fatalf("esperava sucesso após novas tentativas, got %v", err)
	}

	if got := src.callCount.Load(); got != 3 {
		t.Errorf("esperava 3 chamadas (2 falhas + 1 sucesso), got %d", got)
	}
	if got := metricValue(t, observability.SyncRetriesTotal.WithLabelValues(src.name)); got != 2 {
		t.Errorf("sync_retries_total: esperava 2, got %v", got)
	}
	if got := metricValue(t, observability.SyncRunsTotal.WithLabelValues(src.name, triggerPeriodic, "success")); got != 1 {
		t.Errorf("sync_runs_total success: esperava 1, got %v", got)
	}
	if got := metricValue(t, observability.SyncRunsTotal.WithLabelValues(src.name, triggerPeriodic, "failure")); got != 0 {
		t.Errorf("sync_runs_total failure: esperava 0, got %v", got)
	}
	if got := metricValue(t, observability.SyncLastSuccessTimestamp.WithLabelValues(src.name)); int64(got) < before {
		t.Errorf("sync_last_success_timestamp_seconds: esperava >= %d, got %v", before, got)
	}
}

func TestManager_SyncWithRetry_GivesUpAfterMaxAttempts(t *testing.T) {
	src := &flakySource{name: "flaky-gives-up", failures: 100}
	m := NewManager(WithRetryPolicy(fastRetry))

	if err := m.syncWithRetry(context.Background(), src, triggerManual); err == nil {
		t.Fatal("esperava erro depois de esgotar as tentativas")
	}
	if got := src.callCount.Load(); got != int32(fastRetry.MaxAttempts) {
		t.Errorf("esperava %d chamadas, got %d", fastRetry.MaxAttempts, got)
	}
	if got := metricValue(t, observability.SyncRunsTotal.WithLabelValues(src.name, triggerManual, "failure")); got != 1 {
		t.Errorf("sync_runs_total failure: esperava 1, got %v", got)
	}
	if got := metricValue(t, observability.SyncLastSuccessTimestamp.WithLabelValues(src.name)); got != 0 {
		t.Errorf("sync_last_success_timestamp_seconds não deveria ser gravado, got %v", got)
	}
}

func TestManager_SyncWithRetry_StopsWhenContextCanceled(t *testing.T) {
	src := &flakySource{name: "flaky-canceled", failures: 100}
	m := NewManager(WithRetryPolicy(RetryPolicy{MaxAttempts: 10, BaseDelay: time.Hour, MaxDelay: time.Hour}))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	started := time.Now()
	err := m.syncWithRetry(ctx, src, triggerPeriodic)
	if err == nil {
		t.Fatal("esperava erro com context cancelado")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("esperava context.DeadlineExceeded no erro, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("a espera do backoff deveria parar com o context, levou %v", elapsed)
	}
	if got := src.callCount.Load(); got != 1 {
		t.Errorf("esperava 1 chamada antes do cancelamento, got %d", got)
	}
}

func TestManager_Start_InitialSyncRetriesWithoutWaitingNextCycle(t *testing.T) {
	src := &flakySource{name: "flaky-initial", failures: 3}
	m := NewManager(WithRetryPolicy(fastRetry))
	m.Register(src)

	// O ticker da fonte é de 1h: só o retry pode completar a sync dentro do prazo.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	m.Start(ctx)

	if got := src.callCount.Load(); got != 4 {
		t.Errorf("esperava 4 chamadas (3 falhas + 1 sucesso), got %d", got)
	}
	if got := metricValue(t, observability.SyncRunsTotal.WithLabelValues(src.name, triggerInitial, "success")); got != 1 {
		t.Errorf("sync_runs_total success: esperava 1, got %v", got)
	}
}

func TestRetryPolicy_BackoffIsExponentialAndCapped(t *testing.T) {
	p := RetryPolicy{MaxAttempts: 10, BaseDelay: 100 * time.Millisecond, MaxDelay: 1 * time.Second}.normalized()

	cases := []struct {
		attempt int
		full    time.Duration
	}{
		{1, 100 * time.Millisecond},
		{2, 200 * time.Millisecond},
		{3, 400 * time.Millisecond},
		{4, 800 * time.Millisecond},
		{5, 1 * time.Second},
		{9, 1 * time.Second},
	}
	for _, tc := range cases {
		for i := 0; i < 50; i++ {
			got := p.backoff(tc.attempt)
			if got < tc.full/2 || got > tc.full {
				t.Fatalf("attempt %d: espera %v fora de [%v, %v]", tc.attempt, got, tc.full/2, tc.full)
			}
		}
	}
}

func TestMetricsEndpoint_ExposesSyncMetrics(t *testing.T) {
	src := &flakySource{name: "flaky-metrics", failures: 1}
	m := NewManager(WithRetryPolicy(fastRetry))
	if err := m.syncWithRetry(context.Background(), src, triggerPeriodic); err != nil {
		t.Fatalf("sync: %v", err)
	}

	w := httptest.NewRecorder()
	observability.NewMetricsServer("").Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics: status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`catalogo_sync_runs_total{result="success",source="flaky-metrics",trigger="periodic"} 1`,
		`catalogo_sync_retries_total{source="flaky-metrics"} 1`,
		`catalogo_sync_last_success_timestamp_seconds{source="flaky-metrics"}`,
		`catalogo_sync_duration_seconds_count{source="flaky-metrics",type="periodic"} 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics não contém %q", want)
		}
	}
}

// metricValue lê o valor atual de um contador ou gauge.
func metricValue(t *testing.T, m prometheus.Metric) float64 {
	t.Helper()
	var out dto.Metric
	if err := m.Write(&out); err != nil {
		t.Fatalf("ler métrica: %v", err)
	}
	switch {
	case out.Counter != nil:
		return out.Counter.GetValue()
	case out.Gauge != nil:
		return out.Gauge.GetValue()
	default:
		t.Fatalf("métrica sem contador nem gauge: %v", m.Desc())
		return 0
	}
}

// TestWorkerMetricsServer_ExposesScheduledSyncMetrics reproduz o worker: as syncs
// agendadas rodam pelo Manager.Start e o /metrics é o do servidor próprio do worker.
func TestWorkerMetricsServer_ExposesScheduledSyncMetrics(t *testing.T) {
	src := &flakySource{name: "worker-scheduled", failures: 2}
	m := NewManager(WithRetryPolicy(fastRetry))
	m.Register(src)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	m.Start(ctx)

	srv := httptest.NewServer(observability.NewMetricsServer("").Handler)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics: status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, want := range []string{
		`catalogo_sync_runs_total{result="success",source="worker-scheduled",trigger="initial"} 1`,
		`catalogo_sync_retries_total{source="worker-scheduled"} 2`,
		`catalogo_sync_last_success_timestamp_seconds{source="worker-scheduled"}`,
		`catalogo_sync_duration_seconds_count{source="worker-scheduled",type="initial"} 3`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics do worker não contém %q", want)
		}
	}

	// Só GET /metrics é servido.
	if r, err := http.Get(srv.URL + "/health"); err == nil {
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Errorf("/health no servidor de métricas: esperava 404, got %d", r.StatusCode)
		}
	}
}

func TestManager_SourceNames(t *testing.T) {
	m := NewManager()
	if got := m.SourceNames(); got == nil || len(got) != 0 {
		t.Fatalf("sem fontes: esperado lista vazia, obtido %v", got)
	}
	m.Register(&stubSource{name: "salesforce"})
	m.Register(&stubSource{name: "app-go-api"})
	got := m.SourceNames()
	if len(got) != 2 || got[0] != "salesforce" || got[1] != "app-go-api" {
		t.Fatalf("esperado [salesforce app-go-api] na ordem de registro, obtido %v", got)
	}
}

// TestManager_Start_PublishesScheduleGauges: o worker publica, por fonte, o
// intervalo e o início do agendamento que o alerta de sync atrasado usa, mesmo
// quando nenhuma sync deu certo ainda.
func TestManager_Start_PublishesScheduleGauges(t *testing.T) {
	src := &flakySource{name: "schedule-gauges", failures: 100}
	m := NewManager(WithRetryPolicy(RetryPolicy{MaxAttempts: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}))
	m.Register(src)

	before := float64(time.Now().Unix())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	m.Start(ctx)

	if got := metricValue(t, observability.SyncIntervalSeconds.WithLabelValues(src.name)); got != time.Hour.Seconds() {
		t.Errorf("sync_interval_seconds: esperava %v, got %v", time.Hour.Seconds(), got)
	}
	if got := metricValue(t, observability.SyncScheduleStartTimestamp.WithLabelValues(src.name)); got < before || got > float64(time.Now().Unix())+1 {
		t.Errorf("sync_schedule_start_timestamp_seconds fora do intervalo da execução: %v", got)
	}
	if got := metricValue(t, observability.SyncLastSuccessTimestamp.WithLabelValues(src.name)); got != 0 {
		t.Errorf("sem sucesso, last_success deveria seguir 0, got %v", got)
	}
}

// TestManager_TriggerSync_DoesNotPublishScheduleGauges: a sync manual (API) não
// tem agendamento, então não publica intervalo, e o alerta só vê o do worker.
func TestManager_TriggerSync_DoesNotPublishScheduleGauges(t *testing.T) {
	src := &stubSource{name: "manual-only"}
	m := NewManager()
	m.Register(src)
	if err := m.syncWithRetry(context.Background(), src, triggerManual); err != nil {
		t.Fatalf("sync: %v", err)
	}

	w := httptest.NewRecorder()
	observability.NewMetricsServer("").Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := w.Body.String()
	for _, unwanted := range []string{
		`catalogo_sync_interval_seconds{source="manual-only"}`,
		`catalogo_sync_schedule_start_timestamp_seconds{source="manual-only"}`,
	} {
		if strings.Contains(body, unwanted) {
			t.Errorf("/metrics não deveria conter %q sem agendamento", unwanted)
		}
	}
}

// panicSource entra em panic nas primeiras panics chamadas de Sync (simula uma
// resposta externa malformada) e depois funciona.
type panicSource struct {
	name      string
	interval  time.Duration
	panics    int32
	callCount atomic.Int32
}

func (s *panicSource) Name() string                { return s.name }
func (s *panicSource) Source() models.ItemSource   { return models.ItemSource(s.name) }
func (s *panicSource) SyncInterval() time.Duration { return s.interval }
func (s *panicSource) Sync(_ context.Context) error {
	if n := s.callCount.Add(1); n <= s.panics {
		panic(fmt.Sprintf("resposta externa malformada %d", n))
	}
	return nil
}

// Sem o recover na sync agendada, o panic sobe pela goroutine de runSource e
// derruba o binário de teste inteiro, como derrubaria o worker.
func TestManager_Start_InitialSyncPanicDoesNotCrashWorker(t *testing.T) {
	bad := &panicSource{name: "panic-initial", interval: time.Hour, panics: 100}
	good := &stubSource{name: "panic-initial-other"}
	m := NewManager(WithRetryPolicy(fastRetry))
	m.Register(bad)
	m.Register(good)

	panicsBefore := metricValue(t, observability.GoroutinePanicsTotal.WithLabelValues("datasource_initial_sync"))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	m.Start(ctx)

	if got := bad.callCount.Load(); got != 1 {
		t.Errorf("fonte com panic: esperava 1 chamada (panic não é repetido no mesmo ciclo), got %d", got)
	}
	if got := good.callCount.Load(); got != 1 {
		t.Errorf("a outra fonte deveria sincronizar normalmente, got %d chamadas", got)
	}
	if got := metricValue(t, observability.GoroutinePanicsTotal.WithLabelValues("datasource_initial_sync")) - panicsBefore; got != 1 {
		t.Errorf("goroutine_panics_total{goroutine=datasource_initial_sync}: esperava +1, got %+v", got)
	}
	if got := metricValue(t, observability.SyncRunsTotal.WithLabelValues(bad.name, triggerInitial, "failure")); got != 1 {
		t.Errorf("sync_runs_total failure: esperava 1, got %v", got)
	}
	if got := metricValue(t, observability.SyncRunsTotal.WithLabelValues(good.name, triggerInitial, "success")); got != 1 {
		t.Errorf("sync_runs_total success da outra fonte: esperava 1, got %v", got)
	}
}

// Um panic numa sync periódica não tira a fonte do agendamento: o próximo
// ciclo roda e, com a origem corrigida, a sync volta a dar certo.
func TestManager_Start_PeriodicSyncPanicKeepsSourceScheduled(t *testing.T) {
	src := &panicSource{name: "panic-periodic", interval: 20 * time.Millisecond, panics: 2}
	m := NewManager(WithRetryPolicy(fastRetry))
	m.Register(src)

	panicsBefore := metricValue(t, observability.GoroutinePanicsTotal.WithLabelValues("datasource_periodic_sync"))

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	m.Start(ctx)

	// 1ª chamada: sync inicial (panic); 2ª: 1º tick (panic); depois, sucesso.
	if got := src.callCount.Load(); got < 3 {
		t.Fatalf("esperava a fonte seguir agendada depois dos panics (>= 3 chamadas), got %d", got)
	}
	if got := metricValue(t, observability.GoroutinePanicsTotal.WithLabelValues("datasource_periodic_sync")) - panicsBefore; got != 1 {
		t.Errorf("goroutine_panics_total{goroutine=datasource_periodic_sync}: esperava +1, got %+v", got)
	}
	if got := metricValue(t, observability.SyncRunsTotal.WithLabelValues(src.name, triggerInitial, "failure")); got != 1 {
		t.Errorf("sync_runs_total initial failure: esperava 1, got %v", got)
	}
	if got := metricValue(t, observability.SyncRunsTotal.WithLabelValues(src.name, triggerPeriodic, "failure")); got != 1 {
		t.Errorf("sync_runs_total periodic failure: esperava 1, got %v", got)
	}
	if got := metricValue(t, observability.SyncRunsTotal.WithLabelValues(src.name, triggerPeriodic, "success")); got < 1 {
		t.Errorf("sync_runs_total periodic success: esperava >= 1 depois do panic, got %v", got)
	}
}

func TestManager_ScheduledSync_PanicReturnsPanicError(t *testing.T) {
	src := &panicSource{name: "panic-error", interval: time.Hour, panics: 1}
	m := NewManager(WithRetryPolicy(fastRetry))

	err := m.scheduledSync(context.Background(), src, triggerPeriodic)
	var pe *safego.PanicError
	if !errors.As(err, &pe) {
		t.Fatalf("esperava *safego.PanicError, got %T: %v", err, err)
	}
	if pe.Goroutine != "datasource_periodic_sync" {
		t.Errorf("goroutine do panic: esperava datasource_periodic_sync, got %q", pe.Goroutine)
	}

	if err := m.scheduledSync(context.Background(), src, triggerPeriodic); err != nil {
		t.Fatalf("sem panic, a sync agendada deveria dar certo: %v", err)
	}
}
