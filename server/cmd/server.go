package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/cmd/commandenv"
	"github.com/anaregdesign/lantern/server/decisiontrace"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/query"
	domainmetrics "github.com/anaregdesign/lantern/server/metrics"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/readiness"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"

	"connectrpc.com/grpchealth"
	"golang.org/x/sync/errgroup"
)

// App owns the Server lifecycle and long-running goroutines. The composition
// root passes their dependencies to newApp before main calls Run.
type App struct {
	cfg             *provider.Config
	logger          *slog.Logger
	svc             *dataruntime.Executor
	server          *service.LanternServer
	metrics         provider.MetricsServer
	tracing         *provider.Tracing
	domain          *domainmetrics.DomainMetrics
	health          *provider.HealthChecker
	gate            *readiness.Gate
	drainDelay      time.Duration
	shutdownPlan    *service.ShutdownPlan
	backupper       *backup.Backupper
	pump            *replication.Pump
	llm             *provider.LLMEngine
	antiEntropy     *replication.AntiEntropy
	runtime         *dataruntime.ServingRuntime
	graphPolicy     *dataruntime.GraphPolicyOwner
	peerServer      *provider.PeerPlaneServer
	securityWorkers *provider.SecurityWorkers
	security        securityLifecycle
	peerIdentity    interface{ Close() error }
}

// WithShutdownPlan installs one composition-owned latch in both consumers
// before Run. Native desired-state application binds this seam separately.
func (a *App) WithShutdownPlan(plan *service.ShutdownPlan) *App {
	a.shutdownPlan = plan
	if a.server != nil {
		a.server.WithShutdownPlan(plan)
	}
	return a
}

func (a *App) shutdownDrainDelay() time.Duration {
	if a.shutdownPlan != nil {
		return a.shutdownPlan.Capture().Policy.DrainDelay
	}
	return a.drainDelay
}

type securityLifecycle interface {
	Close() error
	Shutdown() error
}

func newApp(
	cfg *provider.Config,
	logger *slog.Logger,
	svc *dataruntime.Executor,
	server *service.LanternServer,
	shutdownPlan *service.ShutdownPlan,
	graphPolicy *dataruntime.GraphPolicyOwner,
	metricsServer provider.MetricsServer,
	tracing *provider.Tracing,
	domain *domainmetrics.DomainMetrics,
	hc *provider.HealthChecker,
	pump *replication.Pump,
	antiEntropy *replication.AntiEntropy,
	gate *readiness.Gate,
	sc provider.ShutdownConfig,
	backupper *backup.Backupper,
	pc provider.PeerConfig,
	engine *provider.LLMEngine,
	runtime *dataruntime.ServingRuntime,
	peerServer *provider.PeerPlaneServer,
	securityWorkers *provider.SecurityWorkers,
	security *provider.SecurityRuntime,
	peerIdentity *provider.PeerIdentityRuntime,
	peerPlane provider.PeerPlaneConfig,
	_ provider.DomainMetricsWired,
	_ provider.CacheGCHooksWired,
) (*App, error) {
	if !server.UsesShutdownPlan(shutdownPlan) || !server.UsesWatcher(graphPolicy) || !graphPolicy.OwnsInstallation(runtime, svc) {
		return nil, errors.New("app requires the exact managed lifecycle and graph owners")
	}
	fingerprint := svc.SearchConfigFingerprint()
	if !security.UsesManagedReplicationWorkers(svc, pump, antiEntropy) || fingerprint == "" || pump.SearchConfigFingerprint() != fingerprint || antiEntropy.SearchConfigFingerprint() != fingerprint || !antiEntropy.UsesPump(pump) {
		return nil, errors.New("app requires the same replication pair with the final Search fingerprint")
	}
	// Wire the replication snapshotter onto svc here (rather than inside
	// newLanternService) because pump itself depends on svc; that cycle
	// is broken by deferring the binding until after both have been
	// constructed. Safe to write the field now — the listener has not
	// started serving yet, so no goroutine can be reading
	// replicationSnapshotter concurrently. enabled reflects "this server
	// is wired to talk to peers": static peer list non-empty OR DNS
	// discovery configured.
	enabled := peerPlane.ListenAddress != "" || len(pc.Peers) > 0 || pc.Discovery == "dns"
	svc.WithReplicationStatus(pump, dataruntime.ReplicationStatusInfo{
		NodeID:  runtime.NodeID(),
		Enabled: enabled,
	})

	// The LLM engine has no service consumer yet (#828). Keeping it on App
	// gives operators a boot-time signal that their LANTERN_LLM_* config parsed.
	logger.Info("llm engine", slog.String("provider", engine.Provider()))

	return &App{
		cfg:             cfg,
		logger:          logger,
		llm:             engine,
		svc:             svc,
		server:          server,
		metrics:         metricsServer,
		tracing:         tracing,
		domain:          domain,
		health:          hc,
		gate:            gate,
		drainDelay:      sc.DrainDelay,
		shutdownPlan:    shutdownPlan,
		backupper:       backupper,
		pump:            pump,
		antiEntropy:     antiEntropy,
		runtime:         runtime,
		graphPolicy:     graphPolicy,
		peerServer:      peerServer,
		securityWorkers: securityWorkers,
		security:        security,
		peerIdentity:    peerIdentity,
	}, nil
}

// clampU32 safely narrows an arbitrary platform-sized int (e.g. a value
// loaded by envconfig.Int) into the uint32 surface exposed by
// GetServerStatusResponse. Negative values collapse to 0 and oversized
// values saturate at math.MaxUint32 — both are the "ceiling does not
// apply" sentinel the admin UI already treats as "no configured limit".
func clampU32(v int) uint32 {
	if v <= 0 {
		return 0
	}
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

// newLanternService converts provider configuration to runtime options.
// Keeping the conversion here lets the runtime stay independent of provider/.
func newLanternService(
	runtime *dataruntime.ServingRuntime,
	sc provider.ScanConfig,
	src provider.SearchConfig,
	rc provider.ReplicationConfig,
	vc provider.ValidationLimits,
	trc provider.TraversalConfig,
	tc provider.TLSConfig,
	cc provider.CacheConfig,
	obs provider.ObservabilityConfig,
	logger *slog.Logger,
	dm *domainmetrics.DomainMetrics,
) *dataruntime.Executor {
	dm.SetCapacityLimits(cc.MaxVertices, cc.MaxEdges)
	svc := runtime.Executor().
		WithAppendObserver(dm.OnMutationLogAppend).
		WithScanLimits(dataruntime.ScanLimits{
			ScanDefaultLimit:           sc.ScanDefaultLimit,
			ScanMaxLimit:               sc.ScanMaxLimit,
			DeleteByPrefixDefaultLimit: sc.DeleteByPrefixDefaultLimit,
			DeleteByPrefixMaxLimit:     sc.DeleteByPrefixMaxLimit,
		}).
		WithGraphReadWorkLimit(sc.GraphReadWorkLimit).
		WithSearchLimits(dataruntime.SearchLimits{
			Enabled:          src.Enabled,
			PositionsEnabled: src.Positions,
			DefaultLimit:     src.DefaultLimit,
			MaxLimit:         src.MaxLimit,
			DefaultMode:      query.ParseMatchMode(src.DefaultMode),
			DefaultMinShould: src.DefaultMinShould,
			Timeout:          src.Timeout,
			MaxQueryBytes:    src.MaxQueryBytes,
			WorkBudget: search.Budget{
				MaxQueryTerms:       int64(src.MaxQueryTerms),
				MaxDictionaryVisits: int64(src.MaxDictionaryVisits),
				MaxPostingVisits:    int64(src.MaxPostingVisits),
				MaxPositionVisits:   int64(src.MaxPositionVisits),
				MaxExpirationVisits: int64(src.MaxExpirationVisits),
			},
			MaxInFlight:     src.MaxInFlight,
			CursorTTL:       src.CursorTTL,
			MaxSessions:     src.MaxSessions,
			MaxSessionHits:  src.MaxSessionHits,
			MaxSessionBytes: src.MaxSessionBytes,
			AnalysisLimits:  src.AnalysisLimits,
		}).
		WithReplicationApplyHook(dm.OnReplicationApply).
		WithValidationRejectHook(dm.OnValidationRejected).
		WithCapacityLimits(dataruntime.CapacityLimits{
			MaxVertices: cc.MaxVertices,
			MaxEdges:    cc.MaxEdges,
		}).
		WithTombstoneClampRejectHook(dm.OnTombstoneClampRejected).
		WithTombstoneTTL(rc.TombstoneTTL).
		WithTraversalTimeout(trc.Timeout).
		WithTraversalLimits(dataruntime.TraversalLimits{
			WorkBudget: graphcache.PPRWorkBudget{
				MaxPushes:       trc.MaxPushes,
				MaxTouchedEdges: trc.MaxTouchedEdges,
			},
			MaxResults: trc.MaxResults,
		}).
		WithHotPathMetrics(provider.ExecutorObservations{DomainMetrics: dm}).
		WithLogger(logger).
		WithStatusInfo(dataruntime.StatusInfo{
			Version:            obs.Version,
			DefaultTTL:         cc.TTL,
			MaxBatchSize:       clampU32(vc.MaxBatchSize),
			MaxKeyBytes:        clampU32(vc.MaxKeyLen),
			ScanDefaultLimit:   sc.ScanDefaultLimit,
			ScanMaxLimit:       sc.ScanMaxLimit,
			TLSEnabled:         tc.CertFile != "" && tc.KeyFile != "" || tc.CertPEM != "" && tc.KeyPEM != "",
			ReplicationEnabled: true,
		})
	// Bind the mutation-log + origin-state samplers so DomainMetrics.Run
	// can populate lantern_mutation_log_fill_ratio,
	// lantern_mutation_log_evicted_total, and
	// lantern_origin_states_count on its tick interval (#221). Done here
	// because newLanternService is the only provider with access to both
	// the log/service and the DomainMetrics instance.
	dm.BindMutationLogSampler(runtime.MutationLogStats)
	dm.BindMutationLogStorageSampler(runtime.MutationLogRetainedStorageBytes)
	dm.BindMutationLogRetiredRowsSampler(func(ctx context.Context) (uint64, error) {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return runtime.MutationLogRetiredRowsPending(ctx)
	})
	dm.BindOriginStatesSampler(svc.OriginStatesCount)
	return svc
}

// newLanternReplicationService wires the streaming replication surface so it
// shares the same *mutationlog.Log as the write path. Metrics are attached
// here to keep the runtime free of provider/metrics imports.
func newLanternReplicationService(
	runtime *dataruntime.ServingRuntime,
	logger *slog.Logger,
	dm *domainmetrics.DomainMetrics,
) *dataruntime.Replication {
	return runtime.Replication().
		WithMetrics(dm).
		WithLogger(logger).
		WithSearchConfig(runtime.Executor())
}

func (a *App) Run(ctx context.Context) (runErr error) {
	// Keep one owner for the complete serving cut until every goroutine has
	// stopped. Wire also invokes this Close path when later construction fails.
	defer func() { runErr = errors.Join(runErr, a.runtime.Close()) }()
	orderly := false
	defer func() {
		if a.peerIdentity != nil {
			if err := a.peerIdentity.Close(); err != nil {
				runErr = errors.Join(runErr, err)
				orderly = false
			}
		}
		if a.security != nil {
			if orderly {
				runErr = errors.Join(runErr, a.security.Shutdown())
			} else {
				runErr = errors.Join(runErr, a.security.Close())
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	// The overall ("") gRPC health entry is owned by the readiness Gate
	// (#188): in single-instance mode it is already SERVING; in
	// multi-peer mode it stays NOT_SERVING until bootstrap completes
	// and replication lag is within LANTERN_MAX_REPLICATION_LAG.
	//
	// Two-phase shutdown for zero-drop rolling updates (#768): the long-
	// running servers serve on serveCtx, NOT the parent ctx. On SIGTERM the
	// drain coordinator first flips readiness to NOT_SERVING (overall ""
	// health + /readyz return 503 so load balancers deregister this
	// instance), holds every listener up for LANTERN_DRAIN_DELAY_SECONDS so
	// in-flight and endpoint-propagation-window requests still complete, and
	// only then cancels serveCtx to begin the real graceful shutdown. With
	// DrainDelay=0 the behaviour matches the historical path bar an
	// immediate, harmless BeginDrain.
	heapStop, heapErrors, err := startBenchHeapObservation(ctx, a)
	if err != nil {
		return err
	}
	if heapStop != nil {
		defer func() { runErr = errors.Join(runErr, heapStop()) }()
	}

	serveCtx, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()

	g, gctx := errgroup.WithContext(serveCtx)
	if heapErrors != nil {
		g.Go(func() error {
			select {
			case err := <-heapErrors:
				return err
			case <-gctx.Done():
				return nil
			}
		})
	}
	// Ready-to-serve instant for GetServerStatus.started_at/uptime (#943).
	// Set after graph recovery and construction, just before the Connect
	// listener starts accepting. MarkStarted uses sync.Once so a hot-reload
	// that re-enters Run does not reset it.
	a.svc.MarkStarted(time.Now())
	g.Go(func() error { return a.server.Run(gctx) })
	g.Go(func() error { return a.peerServer.Run(gctx) })
	g.Go(func() error { return a.securityWorkers.Run(gctx) })
	g.Go(func() error { return a.metrics.Run(gctx) })
	g.Go(func() error { a.domain.Run(gctx); return nil })
	g.Go(func() error { return a.pump.Run(gctx) })
	g.Go(func() error { return a.antiEntropy.Run(gctx) })
	g.Go(func() error { return a.backupper.Run(gctx) })
	drained := false // Read only after errgroup has joined the coordinator.
	g.Go(func() error {
		drained = drainPhaseWithPlan(ctx, gctx.Done(), a.shutdownDrainDelay, a.beginDrain)
		cancelServe()
		return nil
	})
	g.Go(func() error {
		<-gctx.Done()
		a.health.SetServingStatus("", grpchealth.StatusNotServing)
		a.health.Shutdown()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.tracing.Shutdown(shutdownCtx); err != nil {
			a.logger.Warn("otel tracer shutdown returned error", slog.Any("err", err))
			return err
		}
		return nil
	})
	if err := g.Wait(); err != nil {
		return err
	}
	if !drained {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("server stopped without completing the requested drain")
	}
	orderly = true
	return nil
}

// beginDrain latches the readiness Gate into NOT_SERVING (#768) so the
// overall ("") gRPC health entry and /readyz report draining immediately.
// nil-safe so an App constructed without a Gate (tests) is a no-op.
func (a *App) beginDrain() {
	if a.gate == nil {
		return
	}
	a.logger.Info("draining: readiness NOT_SERVING, holding listeners for drain window",
		slog.Duration("drain_delay", a.shutdownDrainDelay()))
	a.gate.BeginDrain()
}

// drainPhase implements the graceful-drain window (#768). It blocks until
// the parent context is cancelled (operator SIGTERM) or serveDone fires (a
// server goroutine failed first). On parent cancellation it calls begin
// once — the caller flips readiness to NOT_SERVING — then holds for
// drainDelay (cut short if serveDone fires meanwhile) so the listeners keep
// serving while load balancers deregister the endpoint. When serveDone
// fires first it returns immediately without draining: an already-failing
// server should shut down without an artificial delay.
func drainPhase(parent context.Context, serveDone <-chan struct{}, drainDelay time.Duration, begin func()) bool {
	return drainPhaseWithPlan(parent, serveDone, func() time.Duration { return drainDelay }, begin)
}

func drainPhaseWithPlan(parent context.Context, serveDone <-chan struct{}, plan func() time.Duration, begin func()) bool {
	select {
	case <-parent.Done():
	case <-serveDone:
		return false
	}
	// Capture immediately before the first shutdown action, not when the
	// coordinator starts. HTTP shutdown will reuse this generation later.
	drainDelay := plan()
	if begin != nil {
		begin()
	}
	if parent.Err() != context.Canceled {
		return false
	}
	if drainDelay <= 0 {
		return true
	}
	timer := time.NewTimer(drainDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-serveDone:
		return false
	}
}

func initializeApp() (*App, func(), error) {
	return initializeAppWithListeners(context.Background(), nil)
}

func main() {
	if err := runMain(); err != nil {
		decisiontrace.WriteStartupFailure(os.Stderr, err)
		slog.Error("server exited with error", slog.Any("err", err))
		os.Exit(1)
	}
}

// Keep os.Exit outside all owned lifetimes. Initialization and abort cleanup
// may release resources, but only App's completed drain can publish CLEAN.
func runMain() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "compact-graph-store" {
		return compactGraphStore(ctx, os.Args[2:], os.Stdout, commandenv.Capture())
	}
	if len(os.Args) > 1 && os.Args[1] == "init-graph-store" {
		return initGraphStore(ctx, os.Args[2:], os.Stdout, commandenv.Capture())
	}
	if len(os.Args) > 1 && os.Args[1] == "data-author" {
		return dataAuthor(ctx, os.Args[2:], os.Stdout, commandenv.Capture())
	}
	if len(os.Args) > 1 && os.Args[1] == "restore-graph-store" {
		return restoreGraphStore(ctx, os.Args[2:], os.Stdout, commandenv.Capture())
	}
	if len(os.Args) > 1 && os.Args[1] == "provision-security" {
		return provisionSecurity(ctx, os.Args[2:], os.Stdout)
	}
	if len(os.Args) > 1 && os.Args[1] == "machine-credential" {
		return machineCredential(ctx, os.Args[2:], os.Stdout)
	}
	if len(os.Args) > 1 && os.Args[1] == "renew-security" {
		return renewSecurity(ctx, os.Args[2:], os.Stdout)
	}
	if len(os.Args) == 2 && (os.Args[1] == "--help" || os.Args[1] == "-h" || os.Args[1] == "help") {
		return writeServerHelp(os.Stdout)
	}
	if len(os.Args) > 1 && os.Args[1] == "init-security" {
		if len(os.Args) != 2 {
			return errors.New("init-security does not accept arguments")
		}
		return initializeSecurity(ctx)
	}

	launch, err := prepareListenerLaunch(ctx, stop)
	if err != nil {
		return fmt.Errorf("native listener launch: %w", err)
	}
	defer launch.Close()
	app, cleanup, err := initializeAppWithListeners(ctx, launch.owner)
	if err != nil {
		return fmt.Errorf("initialize app: %w", err)
	}
	defer cleanup()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if launch.owner != nil {
		app.securityWorkers.ObserveReadiness(os.Stderr)
	}
	if err := launch.acknowledge(); err != nil {
		return fmt.Errorf("native listener adoption: %w", err)
	}

	// Apply runtime mutex/block profile sampling rates as early as
	// possible so any subsequent contention is captured. Both knobs are
	// no-ops when the env vars are unset (#239).
	provider.ApplyRuntimeProfiling(app.cfg.Observability, app.logger)

	app.logger.Info("lantern starting",
		slog.Int("port", app.cfg.Net.Port),
		slog.Duration("default_ttl", app.cfg.Cache.TTL),
		slog.String("metrics_addr", app.cfg.Observability.MetricsAddr),
		slog.Bool("reflection", app.cfg.Observability.EnableReflection),
		slog.String("receipt_wal_mode", string(app.cfg.Receipts.Mode)),
	)

	if err := app.Run(ctx); err != nil {
		return err
	}
	app.logger.Info("server stopped cleanly")
	return nil
}
