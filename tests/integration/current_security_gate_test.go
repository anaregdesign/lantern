package integration_test

// This opt-in native gate crosses production provisioning, provider admission,
// service codecs/output ownership and public SDK transport. Ordinary unit runs
// do not substitute fixture clocks for a configured native time source.
import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	client "github.com/anaregdesign/lantern/sdks/go"
	"github.com/anaregdesign/lantern/server/decisiontrace"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/readiness"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Installed outside the real current-output handler, so the callback sees only
// units that have already passed its final authorization. Unwrap preserves the
// production ResponseController path without changing connection ownership.
type currentExportBoundary struct {
	beforeWrite func([]byte, string)
	afterWrite  func([]byte, int, error)
	done        chan struct{}
}

type currentExportBoundaryWriter struct {
	http.ResponseWriter
	remote   string
	boundary *currentExportBoundary
}

func (w currentExportBoundaryWriter) Write(payload []byte) (int, error) {
	w.boundary.beforeWrite(payload, w.remote)
	n, err := w.ResponseWriter.Write(payload)
	w.boundary.afterWrite(payload, n, err)
	return n, err
}

func (w currentExportBoundaryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func currentFixtureTombstoneTTL(physicalServing bool) time.Duration {
	if physicalServing {
		// Physical Head and receipt scenarios seed independent eight-hour endpoints.
		return 24 * time.Hour
	}
	return time.Hour
}

func TestCurrentSecurityPublicNativeGate(t *testing.T) {
	configuredSourceIntegration := os.Getenv("LANTERN_CURRENT_CONFIGURED_SOURCE_INTEGRATION") == "1"
	controlledReceiptCohort := os.Getenv(currentControlledReceiptCohortEnv) == "1"
	controlledTimeBuild := strings.HasPrefix(currentSourceMarker, "test-build controlled source:")
	if configuredSourceIntegration && controlledTimeBuild || controlledReceiptCohort && (!controlledTimeBuild || configuredSourceIntegration) {
		t.Fatal("configured-source and controlled Receipt cohort runs require their exact build profiles")
	}
	enrolledReceiptCohort := configuredSourceIntegration || controlledReceiptCohort
	adminBrowser := os.Getenv("LANTERN_CURRENT_ADMIN_BROWSER") == "1"
	adminScenario := currentAdminBrowserLog
	if adminBrowser {
		var scenarioErr error
		adminScenario, scenarioErr = parseCurrentAdminBrowserScenario(os.Getenv("LANTERN_CURRENT_ADMIN_BROWSER_MODE"))
		if scenarioErr != nil {
			t.Fatal(scenarioErr)
		}
	}
	// The expanded matrix is additional component evidence only. Ordinary F/Q
	// and the completed Log browser profile keep their original operation count.
	expandedOperationalProof := adminBrowser && adminScenario == currentAdminBrowserOperationalSlow
	serving, servingErr := nativeFixtureServingFromEnv(os.Getenv)
	if servingErr != nil {
		t.Fatal(servingErr)
	}
	renewal := os.Getenv("LANTERN_CURRENT_MEMBERSHIP_GATE") == "1"
	if enrolledReceiptCohort && (serving != nil || adminBrowser || renewal || os.Getenv("LANTERN_NATIVE_LOGIN_GATE") == "1") {
		t.Fatal("the one enrolled Receipt cohort has its own bounded operation plan")
	}
	if os.Getenv("LANTERN_CURRENT_PUBLIC_GATE") != "1" && !renewal {
		t.Skip("requires configured native time; explicit container gate")
	}
	f := newOIDCWireIssuer(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("canonical isolated fixture directory", err)
	}
	var receiptCohort *currentReceiptCohort
	if enrolledReceiptCohort {
		receiptCohort = newCurrentReceiptCohort(t)
	}
	var command *exec.Cmd
	if binary := os.Getenv("LANTERN_CURRENT_FIXTURE_EXPORTER"); binary != "" {
		command = exec.CommandContext(t.Context(), binary, "-test.run=^TestCurrentProvisioningExportPublicFixture$", "-test.v")
	} else {
		command = exec.CommandContext(t.Context(), "go", "test", "./server/internal/security", "-run", "^TestCurrentProvisioningExportPublicFixture$", "-count=1", "-v")
		command.Dir = filepath.Join("..", "..")
	}
	command.Env = append(os.Environ(), "LANTERN_CURRENT_FIXTURE_DIR="+dir, "LANTERN_CURRENT_FIXTURE_ISSUER="+f.provider.URL)
	var out []byte
	publicSlots := make(map[*httptest.Server]int)
	// Three initial servers and one ordinary member-2 restart spare stay
	// continuously owned across independent CONTROL export and native startup.
	// Renewal and the SDK4/operational restart are mutually exclusive campaigns.
	publicServers, releasePublic, err := prepareCurrentGatePublicServers(4, func(id int) (*httptest.Server, error) {
		server, err := newCurrentGatePublicServer(id, serving, net.Listen)
		if err == nil {
			publicSlots[server] = id
			role := "initial"
			if id == 4 {
				role = "member-2-restart-spare"
			}
			t.Logf("current_public_reservation slot=%d role=%s address=%s", id, role, server.Listener.Addr())
		}
		return server, err
	}, func() error {
		var exportErr error
		out, exportErr = command.CombinedOutput()
		return exportErr
	})
	if err != nil {
		t.Fatalf("reserve current public listeners and independent provisioning export: %v\n%s", err, out)
	}
	t.Cleanup(releasePublic)
	restartPublicUsed := false
	restartPublic := func(id int) *httptest.Server {
		t.Helper()
		if id != 2 || restartPublicUsed {
			t.Fatal("only one preowned member-2 public restart is declared")
		}
		restartPublicUsed = true
		return publicServers[3]
	}
	if receiptCohort != nil {
		prepareAuthorityWireSecurityMaterialWithDataOperator(t, dir, receiptCohort.operatorFile)
	} else {
		prepareAuthorityWireSecurityMaterial(t, dir)
	}
	if serving != nil {
		var provision struct {
			MembershipExpires time.Time `json:"membership_expires_at"`
		}
		raw, err := os.ReadFile(filepath.Join(dir, "native-serving-provision.json"))
		if err != nil || json.Unmarshal(raw, &provision) != nil || provision.MembershipExpires.IsZero() {
			t.Fatal("native serving signed membership expiry unavailable")
		}
		serving.MembershipExpires = provision.MembershipExpires
	}
	roots := filepath.Join(dir, "oidc.pem")
	if err := createPrivateTestFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.provider.Certificate().Raw})); err != nil {
		t.Fatal(err)
	}
	var native *nativeLoginWireFixture
	physicalServing := serving != nil && serving.Profile == "physical"
	if os.Getenv("LANTERN_NATIVE_LOGIN_GATE") == "1" && !physicalServing {
		native = newNativeLoginWireFixture(t, dir, roots)
	}
	var servers []*httptest.Server
	var publicCA string
	publicRoots := x509.NewCertPool()
	var controls []graphv1connect.LanternSecurityServiceClient
	var runtimes []*provider.SecurityRuntime
	dataOwners := make(map[int]*service.ServingRuntime)
	var servingLoggers []*slog.Logger
	var slowOwners []*provider.SlowRPCInterceptor
	startupLogLevels := map[int]slog.Level{1: slog.LevelWarn, 2: slog.LevelWarn, 3: slog.LevelWarn}
	var managedLogGeneration uint64
	var managedSlowGeneration uint64
	var managedRateGeneration uint64
	var managedEdgeMode pb.EdgeEndpointMode
	var rateOwners []*provider.RateLimitInterceptor
	var operationalNodes []*currentOperationalFixture
	previousDefaultLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previousDefaultLogger) })
	var initializationCounts []decisiontrace.AcquisitionCounts
	var stops []func()
	var workerStops []func()
	var bootstrapStops []func()
	var exportBoundary atomic.Pointer[currentExportBoundary]
	transport := &http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}
	futureIssuer := f.provider.URL + "/unregistered-after-initialization"
	consumedPublicSlots := make(map[int]bool)
	startNode := func(id int, mode string, s *httptest.Server) {
		slot, reserved := publicSlots[s]
		if !reserved || consumedPublicSlots[slot] {
			t.Fatal("current constructor requires one unused preowned public server")
		}
		consumedPublicSlots[slot] = true
		t.Logf("current_public_adoption node=%d mode=%s slot=%d address=%s", id, mode, slot, s.Listener.Addr())
		var startup *provider.Config
		var err error
		if receiptCohort != nil {
			startup = receiptCohort.startupConfig(t, id)
		} else {
			startup, err = provider.NewConfig(os.Environ())
			if err != nil {
				t.Fatal("captured operational startup values", id, err)
			}
		}
		if expandedOperationalProof {
			// This excluded bootstrap flag builds a real index before any replay;
			// the eleven selected values retain their original captured sources.
			startup.Search.Enabled = true
		}
		receiptConfig := provider.ReceiptConfig{Mode: provider.ReceiptModeGraphOnly}
		var graphSpool provider.GraphSnapshotSpoolConfig
		snapshotCache := provider.NewCacheConfig(startup)
		var data *service.ServingRuntime
		var runtime *provider.SecurityRuntime
		var closeRuntime func()
		var preparedPeer *provider.PeerIdentityRuntime
		var closePreparedPeer func()
		var securityConfig provider.SecurityConfig
		capture := decisiontrace.Start(64)
		if capture == nil {
			t.Fatal("startup diagnostic capture already owned")
		}
		t.Cleanup(capture.Stop)
		if receiptCohort != nil {
			receiptConfig = provider.NewReceiptConfig(startup)
			graphSpool = startup.GraphSnapshotSpool
			securityConfig = provider.NewSecurityConfig(startup)
			runtime, closeRuntime, err = provider.PrepareSecurityRuntime(t.Context(), securityConfig)
			if err != nil {
				t.Fatal("prepare the one security owner", id, err)
			}
			t.Cleanup(closeRuntime)
			preparedPeer, closePreparedPeer, err = provider.PrepareDataAuthorStartup(t.Context(), snapshotCache, startup.PeerPlane, startup.Backup, runtime.PrepareOIDCPeer)
			if err != nil || preparedPeer == nil || closePreparedPeer == nil {
				t.Fatal("first serving must transfer the exact author workload owner", id, err)
			}
			closePreparedPeer = sync.OnceFunc(closePreparedPeer)
			t.Cleanup(closePreparedPeer)
			data, _, err = provider.NewServingRuntime(receiptConfig, snapshotCache, startup.Search, startup.MutationLog, startup.Replication, startup.Backup, nil)
		} else if id == 1 {
			config := durableReceiptWireConfig(filepath.Join(dir, "data-receipts.wal"), hlc.NodeID{byte(id)})
			config.NamespaceFormat = "namespaced-v1"
			if expandedOperationalProof {
				config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
					provider.ConfigureGraphCache(graph, startup.Cache, startup.Search)
					return nil
				}
			}
			if physicalServing {
				config.Receipt.Retention = 6 * time.Hour
				config.Receipt.MaxEntries, config.Receipt.MaxBytes = 1024, 32<<20
				config.Log = mutationlog.Options{Capacity: 1024, SubscriberBuffer: 128}
				config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
					provider.ConfigureGraphCache(graph, provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{Enabled: true})
					return nil
				}
			}
			receiptConfig = freshSnapshotReceiptConfig(config)
			snapshotCache.DataDir, snapshotCache.TTL = t.TempDir(), config.DefaultTTL
			data, err = service.OpenReceiptDatabase(t.Context(), config, true)
		} else {
			graph := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			if expandedOperationalProof {
				provider.ConfigureGraphCache(graph, startup.Cache, startup.Search)
			} else {
				graphcache.EnablePrefixIndex(graph)
			}
			graphSpool = graphSnapshotSpoolConfig(t)
			data, err = service.OpenGraphDatabase(t.Context(), filepath.Join(dir, fmt.Sprintf("graph-%d", id)), hlc.NodeID{byte(id)}, graph, mutationlog.Options{Capacity: 64}, "namespaced-v1")
		}
		if err != nil {
			t.Fatal(err)
		}
		dataOwners[id] = data
		t.Cleanup(func() { _ = data.Close() })
		svc := data.Executor().
			WithScanLimits(service.ScanLimits{
				ScanDefaultLimit:           startup.Scan.ScanDefaultLimit,
				ScanMaxLimit:               startup.Scan.ScanMaxLimit,
				DeleteByPrefixDefaultLimit: startup.Scan.DeleteByPrefixDefaultLimit,
				DeleteByPrefixMaxLimit:     startup.Scan.DeleteByPrefixMaxLimit,
			}).
			WithGraphReadWorkLimit(startup.Scan.GraphReadWorkLimit).
			WithTraversalTimeout(startup.Traversal.Timeout).
			WithTraversalLimits(service.TraversalLimits{WorkBudget: graphcache.PPRWorkBudget{MaxPushes: startup.Traversal.MaxPushes, MaxTouchedEdges: startup.Traversal.MaxTouchedEdges}, MaxResults: startup.Traversal.MaxResults})
		if expandedOperationalProof {
			svc.WithSearchLimits(service.SearchLimits{Enabled: startup.Search.Enabled, PositionsEnabled: startup.Search.Positions,
				MaxInFlight: startup.Search.MaxInFlight, CursorTTL: startup.Search.CursorTTL, MaxSessions: startup.Search.MaxSessions,
				MaxSessionHits: startup.Search.MaxSessionHits, MaxSessionBytes: startup.Search.MaxSessionBytes, AnalysisLimits: startup.Search.AnalysisLimits})
		}
		svc.WithSearchLimits(capturedOperationalSearchLimits(t, startup.Search, svc.SearchPolicyBaseline()))
		if id == 1 || receiptCohort != nil {
			svc.WithTombstoneTTL(currentFixtureTombstoneTTL(physicalServing))
		}
		peer := data.Replication()
		if receiptCohort != nil {
			peer.WithSearchConfig(svc)
		}
		limits := provider.NetConfig{MaxRecvMsgBytes: 1 << 20, MaxSendMsgBytes: 1 << 20, MaxConcurrentStreams: 16}
		certified, err := provider.NewRuntimeCertified(data, svc, peer, limits)
		if err != nil {
			t.Fatal(err)
		}
		if receiptCohort != nil {
			err = provider.BindSecurityData(t.Context(), runtime, data)
		} else {
			securityConfig = loadAuthorityWireSecurityConfig(t, dir, id, f.provider.URL, roots, func(input map[string]any) {
				if native != nil {
					native.configureInput(t, input)
				}
			})
			runtime, closeRuntime, err = provider.NewSecurityRuntime(t.Context(), securityConfig, data)
		}
		capture.Stop()
		observations, dropped := capture.Drain()
		for _, observation := range observations {
			raw, encodeErr := json.Marshal(observation)
			if encodeErr != nil {
				t.Fatal(encodeErr)
			}
			t.Logf("current_startup_observation node=%d mode=%s dropped=%d event=%s", id, mode, dropped, raw)
		}
		t.Logf("current_constructor node=%d mode=%s passed=%t", id, mode, err == nil)
		if err != nil {
			t.Fatal("current constructor", id, err)
		}
		if receiptCohort == nil {
			t.Cleanup(closeRuntime)
		}
		logOwner := provider.NewServingLogger(provider.ObservabilityConfig{LogLevel: startupLogLevels[id], LogLevelFromEnvironment: true})
		logger := provider.NewLogger(logOwner).With("fixture_member", id)
		logging, err := provider.NewManagedLogRuntime(t.Context(), runtime, logOwner)
		if err != nil {
			t.Fatal("restore managed log owner before public listener", id, err)
		}
		if id == 2 && managedLogGeneration != 0 && startupLogLevels[id] == slog.LevelDebug {
			// The existing controlled restart supplies a conflicting startup
			// value. Verify the recovered logger before publishing its listener.
			assertCurrentLogFilter(t, logger, slog.LevelWarn)
		}
		servingLoggers = append(servingLoggers, logger)
		runtimes = append(runtimes, runtime)
		stops = append(stops, closeRuntime)
		health := provider.NewHealthChecker()
		var workload *provider.PeerIdentityRuntime
		var closeWorkload func()
		if receiptCohort != nil {
			workload, _, err = provider.NewWorkloadPeerIdentity(t.Context(), startup.PeerPlane, runtime, preparedPeer)
			if err != nil || workload != preparedPeer {
				t.Fatal("native data workload must borrow the prepared owner", id, err)
			}
			if err := provider.CertifyDataAuthorStartup(t.Context(), snapshotCache, workload); err != nil {
				t.Fatal("live author startup certification", id, err)
			}
			closeWorkload = closePreparedPeer
		} else if renewal {
			if securityConfig.ProvisionedPeer == nil {
				t.Fatal("signed data workload input missing")
			}
			config := *securityConfig.ProvisionedPeer
			config.Identity.StateMode = "resume"
			var closePeer func()
			workload, closePeer, err = provider.NewWorkloadPeerIdentity(t.Context(), config, runtime, nil)
			if err != nil {
				t.Fatal("native data workload", err)
			}
			closeWorkload = sync.OnceFunc(closePeer)
			t.Cleanup(closeWorkload)
		}
		scheduleResolver := provider.NewWorkloadPeerResolver(workload)
		lifecycleGate := readiness.NewGate(startup.Readiness.MaxLag, false, nil)
		if receiptCohort != nil {
			lifecycleGate = provider.NewServingReadinessGate(startup.Readiness, startup.Peer, scheduleResolver, health, runtime)
		}
		backupConfig := startup.Backup
		backupConfig.Dir, backupConfig.InstanceID = t.TempDir(), "managed-backup-fixture"
		backupConfig.NamespaceFormat = data.DataNamespaceFormat()
		backupConfig.RestoreOnStart, backupConfig.RestoreRequired = false, false
		producer, err := provider.NewBackupper(backupConfig, receiptConfig, data, svc, certified, prometheus.NewRegistry(), logger)
		if err != nil {
			t.Fatal("actual backup producer", id, err)
		}
		operationalRuntime, err := provider.NewManagedOperationalRuntime(t.Context(), runtime, provider.NewOperationalBootstrapConfig(startup))
		if err != nil {
			t.Fatal("verified operational policy recovery", id, err)
		}
		slowOwner := provider.NewSlowRPCInterceptorProvider(startup.Observability, logger)
		slowCertified, err := provider.NewManagedSlowRPCRuntime(t.Context(), operationalRuntime, slowOwner, startup.Observability)
		if err != nil {
			t.Fatal("actual slow RPC owner recovery", id, err)
		}
		rateOwner := provider.NewRateLimitInterceptorProvider(startup.RateLimit, nil)
		rateRecovery, err := provider.NewRateRecoveryRuntime(runtime, rateOwner)
		if err != nil {
			t.Fatal("rate recovery owner", err)
		}
		rateCertified, err := provider.NewManagedRateRuntime(t.Context(), operationalRuntime, rateOwner, rateRecovery)
		if err != nil {
			t.Fatal("actual rate owner recovery", id, err)
		}
		validator := provider.NewValidationInterceptor(startup.Validation)
		requestRuntime, err := provider.NewManagedRequestRuntime(t.Context(), operationalRuntime, svc, validator)
		if err != nil {
			t.Fatal("actual request owner recovery", id, err)
		}
		backupMarker, err := provider.NewManagedBackupRuntime(t.Context(), operationalRuntime, producer)
		if err != nil {
			t.Fatal("actual backup owner recovery", id, err)
		}
		graphPolicy, err := provider.NewGraphPolicyOwner(startup.Cache, data, svc, certified)
		if err != nil {
			t.Fatal("actual graph policy owner", err)
		}
		capacityMarker, err := provider.NewManagedCapacityRuntime(t.Context(), operationalRuntime, graphPolicy)
		if err != nil {
			t.Fatal("actual capacity owner recovery", err)
		}
		lifecycleMarker, err := provider.NewManagedLifecycleRuntime(t.Context(), operationalRuntime, startup.Shutdown, startup.Readiness, lifecycleGate)
		if err != nil {
			t.Fatal("actual lifecycle owner recovery", err)
		}
		shutdownPlan, err := provider.NewManagedShutdownPlan(lifecycleMarker)
		if err != nil {
			t.Fatal("actual shared shutdown plan", err)
		}
		searchMarker, err := provider.NewManagedSearchRuntime(t.Context(), operationalRuntime, svc)
		if err != nil {
			t.Fatal("actual Search engine recovery", err)
		}
		scheduleTransport, err := provider.NewWorkloadPeerTransport(workload, limits)
		if err != nil {
			t.Fatal("actual scheduling peer transport", err)
		}
		installer, err := provider.NewSnapshotInstallerSelection(receiptConfig, graphSpool, startup.PeerPlane, snapshotCache, startup.Search, data, svc, logger, certified)
		if err != nil {
			t.Fatal("Snapshot installer selection", err)
		}
		replicationMarker, err := provider.NewManagedReplicationRuntime(t.Context(), operationalRuntime, startup.Peer, startup.AntiEntropy, scheduleResolver, startup.Replication, scheduleTransport, svc, data.GraphCache(), nil, nil, lifecycleGate, logger, installer, certified, searchMarker)
		if err != nil {
			t.Fatal("actual replication scheduling recovery", err)
		}
		schedulePump, pumpErr := provider.NewManagedReplicationPump(replicationMarker)
		scheduleAnti, antiErr := provider.NewManagedAntiEntropyDriver(replicationMarker)
		if pumpErr != nil || antiErr != nil || !runtime.UsesManagedReplicationWorkers(svc, schedulePump, scheduleAnti) {
			t.Fatal("actual registered replication worker pair", pumpErr, antiErr)
		}
		operationalCertified, err := provider.NewManagedOperationalCertified(t.Context(), runtime, operationalRuntime, svc, slowCertified, rateCertified, requestRuntime, backupMarker, capacityMarker, lifecycleMarker, searchMarker, replicationMarker)
		if err != nil {
			t.Fatal("operational owner certification", id, err)
		}
		slowOwners = append(slowOwners, slowOwner)
		public, err := provider.NewPublicSecurityCertified(runtime, provider.TLSConfig{}, workload, data, svc, certified, logging, operationalCertified)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := provider.NewOIDCPublicReceiptsCertified(receiptConfig, runtime, data, svc, producer, certified, public); err != nil {
			t.Fatal("actual backup and public receipt activation", id, err)
		}
		// These are the same strong constructor results certified above; the
		// additional matrix observes and runs them without replacing any owner.
		operational := &currentOperationalFixture{Runtime: runtime, Primary: svc, Slow: slowOwner, Rate: rateOwner,
			Backupper: producer, ShutdownPlan: shutdownPlan, Pump: schedulePump, Anti: scheduleAnti, Gate: lifecycleGate,
			RequestObserve: requestRuntime.ObserveOperationalPolicy}
		operational.CapacitySnapshot = func() (*pb.OperationalCapacityValues, uint64) {
			actual := graphPolicy.Snapshot()
			return &pb.OperationalCapacityValues{GcEdgeBudget: int64(actual.Config.GCEdgeBudget), GcIntervalSeconds: int64(actual.Config.GCInterval / time.Second),
				MaxEdges: int64(actual.Config.MaxEdges), MaxEdgeCausalEntries: int64(actual.Config.MaxEdgeCausalEntries), MaxVertexCausalEntries: int64(actual.Config.MaxVertexCausalEntries), MaxVertices: int64(actual.Config.MaxVertices)}, actual.Generation
		}
		workers := provider.NewSecurityWorkers(runtime, workload, lifecycleGate, logger)
		owned, cancelOwned := context.WithCancel(t.Context())
		var lifecycleMu sync.Mutex
		var joins []<-chan error
		var closePrivate func()
		var closeBootstrapSecurity func()
		stopped := false
		launchOwned := func(run func(context.Context) error) {
			lifecycleMu.Lock()
			defer lifecycleMu.Unlock()
			if stopped {
				t.Error("cannot start a stopped operational fixture")
				return
			}
			done := make(chan error, 1)
			joins = append(joins, done)
			go func() { done <- run(owned) }()
		}
		operational.start = sync.OnceFunc(func() {
			if expandedOperationalProof {
				launchOwned(graphPolicy.RunGC)
				launchOwned(producer.Run)
			}
			launchOwned(schedulePump.Run)
			launchOwned(scheduleAnti.Run)
		})
		operational.startSecurity = sync.OnceFunc(func() {
			if receiptCohort == nil {
				launchOwned(workers.Run)
				return
			}
			bootstrap, cancel := context.WithCancel(owned)
			done := make(chan error, 1)
			go func() { done <- workers.Run(bootstrap) }()
			closeBootstrapSecurity = sync.OnceFunc(func() {
				cancel()
				if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
					t.Error("native startup readiness worker", err)
				}
			})
			bootstrapStops = append(bootstrapStops, closeBootstrapSecurity)
		})
		operational.stop = sync.OnceFunc(func() {
			lifecycleMu.Lock()
			stopped = true
			cancelOwned()
			pending := append([]<-chan error(nil), joins...)
			lifecycleMu.Unlock()
			for _, done := range pending {
				if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
					t.Error("owned operational fixture worker", err)
				}
			}
			if closeBootstrapSecurity != nil {
				closeBootstrapSecurity()
			}
			if closePrivate != nil {
				closePrivate()
			}
			if closeWorkload != nil {
				closeWorkload()
			}
		})
		operationalNodes = append(operationalNodes, operational)
		workerStops = append(workerStops, operational.stop)
		t.Cleanup(operational.stop)
		rateOwners = append(rateOwners, rateOwner)
		if receiptCohort != nil {
			var private *provider.PeerPlaneServer
			private, closePrivate, err = provider.NewPeerPlaneServer(startup.PeerPlane, workload, peer, limits, logger, certified, nil)
			if err != nil {
				t.Fatal("native authenticated Receipt peer listener", id, err)
			}
			launchOwned(private.Run)
		}
		listener, err := provider.NewPublicLanternListener(s.Listener, limits, provider.TLSConfig{}, provider.ObservabilityConfig{}, provider.CORSConfig{}, svc, runtime, provider.ChangeConfig{Enabled: true, Options: service.ChangeServiceOptions{CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{13}}}, CurrentKeyVersion: 1, Heartbeat: 100 * time.Millisecond}}, validator, rateOwner, nil, nil, slowOwner, health, logger, public, rateRecovery)
		if err != nil {
			t.Fatal(err)
		}
		// Keep the actual owned http.Server, including ConnContext/ConnState and h2
		// budgets; copying only Handler would bypass production connection credit.
		s.Config = listener.Server()
		if id == 1 {
			next := s.Config.Handler
			s.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if boundary := exportBoundary.Load(); boundary != nil && req.URL.Path == graphv1connect.LanternServiceBackupSnapshotProcedure {
					defer close(boundary.done)
					w = currentExportBoundaryWriter{w, req.RemoteAddr, boundary}
				}
				next.ServeHTTP(w, req)
			})
		}
		if serving != nil && id == 1 {
			s.EnableHTTP2 = true
			publicCA = configureNativeFixtureServingTLS(t, s, serving)
			raw, err := os.ReadFile(publicCA)
			roots := x509.NewCertPool()
			if err != nil || !roots.AppendCertsFromPEM(raw) {
				t.Fatal("native serving public trust unavailable")
			}
			tlsTransport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
			t.Cleanup(tlsTransport.CloseIdleConnections)
			transport.Transport = authIngressRoundTripper{tlsTransport}
			s.StartTLS()
			s.URL = fmt.Sprintf("https://127.0.0.1:%d", serving.ListenPort)
		} else if receiptCohort != nil || os.Getenv("LANTERN_CURRENT_PUBLIC_SDK4") == "1" {
			s.EnableHTTP2 = true
			ca := configureSDKServerTLS(t, s)
			raw, err := os.ReadFile(ca)
			if err != nil || !publicRoots.AppendCertsFromPEM(raw) {
				t.Fatal("cohort public trust unavailable")
			}
			if id == 1 {
				publicCA = ca
				tlsTransport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: publicRoots, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
				transport.Transport = authIngressRoundTripper{tlsTransport}
				t.Cleanup(tlsTransport.CloseIdleConnections)
			}
			s.StartTLS()
		} else {
			s.Start()
		}
		// Keep the existing adopted-server cleanup order. The inventory also
		// closes unused/partial reservations; httptest.Server.Close is idempotent.
		t.Cleanup(s.Close)
		if expandedOperationalProof {
			operational.start()
		}
		if renewal || expandedOperationalProof && managedSlowGeneration != 0 {
			operational.startSecurity()
		}
		if serving != nil {
			t.Cleanup(s.CloseClientConnections)
		}
		servers = append(servers, s)
		controls = append(controls, graphv1connect.NewLanternSecurityServiceClient(transport, s.URL))
	}
	restartNode := func(id int) {
		t.Helper()
		if err := dataOwners[id].Close(); err != nil {
			t.Fatal("close graph before same-volume restart", id, err)
		}
		startNode(id, "resume", restartPublic(id))
	}
	// Every fixed member is initialized explicitly with the same required
	// operator input before any owner serves. All normal starts hard-resume.
	for id := 1; id <= 3; id++ {
		var config provider.SecurityConfig
		initialize := provider.InitializeSecurity
		if receiptCohort != nil {
			raw, _ := authorityWireSecurityJSON(t, dir, id, f.provider.URL, roots)
			config = receiptCohort.initializationConfig(t, dir, id, raw)
			initialize = provider.InitializeSecurityWithDataAuthor
		} else {
			config = loadAuthorityWireSecurityConfig(t, dir, id, f.provider.URL, roots, func(input map[string]any) {
				if native != nil {
					native.configureInput(t, input)
				}
			})
		}
		capture := decisiontrace.Start(64)
		if capture == nil {
			t.Fatal("initialization diagnostic capture already owned")
		}
		counts, initErr := initialize(t.Context(), config)
		initializationCounts = append(initializationCounts, counts)
		capture.Stop()
		observations, dropped := capture.Drain()
		for _, observation := range observations {
			raw, encodeErr := json.Marshal(observation)
			if encodeErr != nil {
				t.Fatal(encodeErr)
			}
			t.Logf("current_startup_observation node=%d mode=fresh dropped=%d event=%s", id, dropped, raw)
		}
		t.Logf("current_constructor node=%d mode=fresh passed=%t", id, initErr == nil)
		if initErr != nil {
			t.Fatal("explicit native initialization", id, initErr)
		}
	}
	if receiptCohort != nil {
		receiptCohort.signGenesis(t)
	}
	for id := 1; id <= 3; id++ {
		startNode(id, "resume", publicServers[id-1])
	}
	if receiptCohort != nil {
		for _, node := range operationalNodes {
			node.start()
			node.startSecurity()
		}
	}
	timeout := 180 * time.Second
	if serving != nil {
		timeout += serving.Lifetime
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	for i, runtime := range runtimes {
		for !runtime.Ready(ctx) {
			if ctx.Err() != nil {
				t.Fatal("native time/quorum readiness", i, ctx.Err())
			}
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	// Every proposer has now completed its own startup recovery. A later
	// proposer's recovery may have advanced an earlier owner's native prefix
	// after that owner's first Ready result. Observe convergence of the installed
	// prefix before checking current leases again; a laggard can still be Ready
	// at its older local prefix. Floors are observation only, never authority or
	// a replacement custody checkpoint. Public requests are still attempted once.
	for {
		var slot uint64
		var prefix [32]byte
		converged := true
		for i, runtime := range runtimes {
			raw, err := runtime.ExportCurrentAuthorityFloors()
			if err != nil {
				t.Fatal("observe native startup prefix", i, err)
			}
			var floors struct {
				B struct {
					ControlSlot   uint64
					ControlPrefix []byte
				}
			}
			if json.Unmarshal(raw, &floors) != nil || floors.B.ControlSlot == 0 || len(floors.B.ControlPrefix) != len(prefix) {
				t.Fatal("invalid native startup prefix observation", i)
			}
			observedPrefix := [32]byte(floors.B.ControlPrefix)
			if observedPrefix == [32]byte{} {
				t.Fatal("empty native startup prefix observation", i)
			}
			if i == 0 {
				slot, prefix = floors.B.ControlSlot, observedPrefix
			} else if floors.B.ControlSlot != slot || observedPrefix != prefix {
				converged = false
			}
		}
		allReady := converged
		if converged {
			for _, runtime := range runtimes {
				if !runtime.Ready(ctx) {
					allReady = false
				}
			}
		}
		if allReady {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("native cohort readiness after startup recovery", ctx.Err())
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
	if renewal {
		runCurrentMembershipGate(t, f, dir, servers, runtimes, workerStops, func(id int) (*httptest.Server, *provider.SecurityRuntime, func()) {
			restartNode(id)
			last := len(runtimes) - 1
			return servers[last], runtimes[last], workerStops[last]
		})
		return
	}
	t.Log(currentSourceMarker)
	if physicalServing {
		t.Run("physical fixture serving export", func(t *testing.T) {
			runPhysicalFixtureServing(t, ctx, dir, servers[0].URL, controls[0], transport, serving)
		})
		return
	}
	token := f.token(t, "admin", func(c map[string]any) {
		c["iat"] = time.Now().Add(-time.Minute).Unix()
		c["auth_time"] = time.Now().Add(-time.Hour).Unix()
	})
	if receiptCohort != nil {
		confirmed := t.Run("enrolled Receipt data cohort", func(t *testing.T) {
			receiptCohort.confirmServing(t, ctx, transport, servers, dataOwners, token)
		})
		// Controlled policy assertions advance each resident owner themselves so
		// they can distinguish committed policy from its pending effect.
		for _, stop := range bootstrapStops {
			stop()
		}
		if !confirmed {
			return
		}
	}
	if native != nil {
		runNativeLoginWireGate(t, ctx, native, servers, controls, token, transport, &exportBoundary, serving)
		if serving == nil {
			runNativeRegistrationWireGate(t, ctx, native, servers, controls, token, transport)
		}
		return
	}
	if os.Getenv("LANTERN_CURRENT_PUBLIC_SDK4") == "1" {
		runCurrentPublicSDK4(t, servers[0], token, publicCA)
	}
	// HTTP/1 and browser cases use the same pinned cohort roots as SDK4,
	// with a separate connection pool and HTTP/2 explicitly disabled.
	http1Transport := http.DefaultTransport.(*http.Transport).Clone()
	http1Transport.TLSClientConfig = &tls.Config{RootCAs: publicRoots, MinVersion: tls.VersionTLS12}
	http1Transport.Protocols = new(http.Protocols)
	http1Transport.Protocols.SetHTTP1(true)
	t.Cleanup(http1Transport.CloseIdleConnections)
	browserDo := func(t *testing.T, req *http.Request) *http.Response {
		t.Helper()
		return wireBrowserDo(t, req, http1Transport)
	}
	browserLoginStart := func(t *testing.T, cookies []*http.Cookie) *http.Response {
		t.Helper()
		return f.browserLoginStart(t, cookies, http1Transport)
	}
	var principal *pb.GetCurrentPrincipalResponse
	var ordinaryReview *pb.CurrentSecurityReview
	runCase := func(name string, body func(*testing.T)) {
		if enrolledReceiptCohort {
			switch name {
			case "public protocols and full binding", "ordinary review apply foreign status", "sdk and typed data response", "reader scoped read and no write grant", "original stop observation remains separate from Apply":
			default:
				return
			}
		}
		t.Run(name, body)
	}

	runCase("public protocols and full binding", func(t *testing.T) {
		for _, mode := range []struct {
			name    string
			options []connect.ClientOption
			http    *http.Client
		}{{"h2-connect-proto", nil, transport}, {"h2-connect-json", []connect.ClientOption{connect.WithProtoJSON()}, transport}, {"h2-grpc", []connect.ClientOption{connect.WithGRPC()}, transport}, {"h2-grpc-web", []connect.ClientOption{connect.WithGRPCWeb()}, transport}, {"http1-connect-json", []connect.ClientOption{connect.WithProtoJSON()}, &http.Client{Transport: authIngressRoundTripper{http1Transport}}}} {
			if enrolledReceiptCohort && mode.name != "h2-connect-proto" {
				continue
			}
			t.Run(mode.name, func(t *testing.T) {
				c := graphv1connect.NewLanternSecurityServiceClient(mode.http, servers[0].URL, mode.options...)
				result, e := c.GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
				if e != nil {
					t.Fatal(e)
				}
				if _, e = client.CurrentSecurityVersionBinding(result.Msg.Version); e != nil {
					t.Fatal(e)
				}
				principal = result.Msg
			})
		}
		t.Run("bounded management recovery while data admission is exhausted", func(t *testing.T) {
			owner := rateOwners[0]
			before := owner.Snapshot()
			if err := owner.Configure(0.000001, 1); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := owner.Configure(before.Config.RPS, before.Config.Burst); err != nil {
					t.Error("restore isolated fixture admission", err)
				}
			})
			if !owner.Allow() || owner.Allow() {
				t.Fatal("isolated ordinary admission did not exhaust")
			}
			if _, err := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{})); err != nil {
				t.Fatal("bounded recovery lost authenticated principal", err)
			}
			if _, err := controls[0].GetLogSettings(ctx, securityWireRequest(token, &pb.GetLogSettingsRequest{})); err != nil {
				t.Fatal("bounded recovery lost authorized settings", err)
			}
			if _, err := controls[0].GetCurrentPrincipal(ctx, securityWireRequest("invalid-bearer", &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
				t.Fatal("recovery allowance bypassed current authentication", err)
			}
			data := graphv1connect.NewLanternServiceClient(transport, servers[0].URL)
			if _, err := data.GetServerStatus(ctx, securityWireRequest(token, &pb.GetServerStatusRequest{})); connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Fatal("data/operations borrowed management allowance", err)
			}
		})
	})
	if principal == nil {
		// A focused subtest still needs the common native principal setup.
		current, err := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
		if err != nil {
			t.Fatal("no qualified principal", err)
		}
		principal = current.Msg
	}
	var operationalAcceptance *currentOperationalAcceptance
	if expandedOperationalProof {
		reader := f.token(t, "reader", func(claims map[string]any) {
			claims["iat"] = time.Now().Add(-time.Minute).Unix()
			delete(claims, "auth_time")
		})
		queryReader := f.token(t, "operational-query-reader", func(claims map[string]any) {
			claims["iat"] = time.Now().Add(-time.Minute).Unix()
			delete(claims, "auth_time")
		})
		machine, readErr := os.ReadFile(filepath.Join(dir, "machine.token"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		operationalAcceptance = beginCurrentOperationalAcceptance(t, ctx, controls, operationalNodes, transport, servers, token, reader, queryReader, string(machine))
	}
	runCase("ordinary review apply foreign status", func(t *testing.T) {
		before := principal.Version
		ordinaryToken := f.token(t, "admin", func(c map[string]any) { c["iat"] = time.Now().Add(-time.Minute).Unix(); delete(c, "auth_time") })
		change := &pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "wire_ordinary", Name: "Ordinary no recent-auth age gate"}}}
		prepared, e := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(ordinaryToken, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: before.CurrentProfile, ExpectedCut: before.CurrentCut, Changes: []*pb.SecurityChange{change, {Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: principal.Identity, RoleId: "wire_ordinary"}}}}}}))
		if e != nil {
			t.Fatal("prepare", e)
		}
		review := prepared.Msg.CurrentReview
		ordinaryReview = proto.Clone(review).(*pb.CurrentSecurityReview)
		if review == nil || review.ChangeId == nil || len(review.IntentDigest) != 32 || prepared.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_ORDINARY {
			t.Fatal("full server-owned review", prepared.Msg)
		}
		applied, e := controls[0].ApplySecurityChanges(ctx, securityWireRequest(ordinaryToken, &pb.ApplySecurityChangesRequest{CurrentReview: review}))
		var original *pb.CurrentSecurityOriginalOutcome
		if e == nil {
			original = applied.Msg.GetCurrentResult().GetOriginal()
		}
		if original == nil {
			original = awaitCurrentPublicOriginal(t, ctx, controls[0], token, review)
		}
		if original.GetDisposition() != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
			t.Fatal("original apply", original)
		}
		for i, c := range controls {
			// Apply invalidates old renewal; only status reads are retried while
			// the regular native worker obtains authority for the new cut.
			deadline := time.Now().Add(15 * time.Second)
			for {
				status, e := c.GetSecurityChangeStatus(ctx, securityWireRequest(token, &pb.GetSecurityChangeStatusRequest{CurrentProfile: review.Profile, CurrentChangeId: review.ChangeId, CurrentIntentDigest: review.IntentDigest}))
				if e != nil && connect.CodeOf(e) != connect.CodeUnavailable {
					t.Fatal("valid credential misclassified during committed-cut renewal", i, e)
				}
				if e == nil && proto.Equal(status.Msg.GetCurrentResult().GetOriginal(), original) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("exact foreign original", i, status, e)
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(100 * time.Millisecond):
				}
			}
		}
		// A bad credential remains a single-attempt authentication refusal;
		// it must never enter the valid-credential renewal retry path above.
		if _, err := controls[0].GetSecurityChangeStatus(ctx, securityWireRequest("invalid-bearer", &pb.GetSecurityChangeStatusRequest{CurrentProfile: review.Profile, CurrentChangeId: review.ChangeId, CurrentIntentDigest: review.IntentDigest})); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatal("invalid credential was converted to retryable authority loss", err)
		}
		current, e := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
		if e != nil {
			t.Fatal(e)
		}
		b1, _ := client.CurrentSecurityVersionBinding(before)
		b2, e := client.CurrentSecurityVersionBinding(current.Msg.Version)
		if e != nil || b1 == b2 || proto.Equal(before.CurrentCut, current.Msg.Version.CurrentCut) {
			t.Fatal("post-Apply cut recapture", e)
		}
		if _, e := controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{ExpectedRevision: 1, ChangeId: bytes.Repeat([]byte{1}, 16), Changes: []*pb.SecurityChange{change}})); connect.CodeOf(e) != connect.CodeInvalidArgument {
			t.Fatal("legacy scalar refusal", e)
		}
		t.Run("managed log policy", func(t *testing.T) {
			// These observations never call Ready: a committed policy must not
			// be reported as installed in any other member's logger.
			initial := make([]*pb.GetLogSettingsResponse, len(controls))
			for i, control := range controls {
				initial[i] = awaitCurrentLogSettings(t, ctx, control, ordinaryToken, 0)
				state := initial[i]
				if state.SchemaVersion != 1 || state.Member != uint32(i+1) || state.EffectiveLevel != pb.ManagedLogLevel_MANAGED_LOG_LEVEL_WARN || state.Source != pb.LogSettingsSource_LOG_SETTINGS_SOURCE_ENVIRONMENT || state.Desired != nil || state.AppliedGeneration != 0 || state.AppliedCut != nil || state.Adoption != pb.LogPolicyAdoptionState_LOG_POLICY_ADOPTION_STATE_UNADOPTED || state.Application != pb.LogSettingsApplicationState_LOG_SETTINGS_APPLICATION_STATE_APPLIED || state.Error != pb.LogSettingsError_LOG_SETTINGS_ERROR_NONE || state.RestartRequired || state.Version == nil {
					t.Fatalf("member %d initial log ownership: %v", i+1, state)
				}
				assertCurrentLogFilter(t, servingLoggers[i], slog.LevelWarn)
			}
			version := initial[0].Version
			intent := func(level pb.ManagedLogLevel) []*pb.SecurityChange {
				return []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutLogPolicy{PutLogPolicy: &pb.ManagedLogPolicy{Version: 1, Level: level}}}}
			}
			prepare := func(t *testing.T, version *pb.SecurityVersion, changes []*pb.SecurityChange) *pb.CurrentSecurityReview {
				t.Helper()
				response, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(ordinaryToken, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: version.CurrentProfile, ExpectedCut: version.CurrentCut, Changes: changes}}))
				if err != nil || response.Msg.CurrentReview == nil || response.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_ORDINARY {
					t.Fatal("ordinary typed log review", response, err)
				}
				return response.Msg.CurrentReview
			}
			t.Run("authorization and malformed intent refuse without mutation", func(t *testing.T) {
				expired := f.token(t, "admin", func(c map[string]any) {
					c["iat"] = f.accessIssuedAt.Add(-2 * time.Hour).Unix()
					c["exp"] = f.accessIssuedAt.Add(-time.Hour).Unix()
					delete(c, "auth_time")
				})
				for _, credential := range []struct{ name, value string }{{"invalid", "invalid-bearer"}, {"expired", expired}} {
					// These calls are single attempts: authentication failures must
					// never enter the current-renewal observation retry helper.
					if _, err := controls[0].GetLogSettings(ctx, securityWireRequest(credential.value, &pb.GetLogSettingsRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
						t.Fatal(credential.name, "Bearer disclosed log settings", err)
					}
				}
				reader := f.token(t, "reader", func(c map[string]any) { c["iat"] = time.Now().Add(-time.Minute).Unix(); delete(c, "auth_time") })
				if _, err := controls[0].GetLogSettings(ctx, securityWireRequest(reader, &pb.GetLogSettingsRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
					t.Fatal("reader disclosed managed operational settings", err)
				}
				machine, err := os.ReadFile(filepath.Join(dir, "machine.token"))
				if err != nil {
					t.Fatal(err)
				}
				machineSelf, err := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(string(machine), &pb.GetCurrentPrincipalRequest{}))
				if err != nil || machineSelf.Msg.Identity.GetKind() != pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_MACHINE || machineSelf.Msg.Identity.GetMachineName() != "public-worker" {
					t.Fatal("native fixture token was not authenticated as the registered machine", err)
				}
				machineManages := false
				for _, role := range machineSelf.Msg.Roles {
					machineManages = machineManages || role.Id == "security_admin"
				}
				if !machineManages {
					t.Fatal("machine class refusal lacks the fixture management Role")
				}
				// GetLogSettings itself requires security.manage. Its positive
				// control separates the trusted machine mutation prohibition from
				// the reader's ordinary missing-permission refusal below.
				_ = awaitCurrentLogSettings(t, ctx, controls[0], string(machine), 0)
				for _, credential := range []string{reader, string(machine)} {
					_, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(credential, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: version.CurrentProfile, ExpectedCut: version.CurrentCut, Changes: intent(pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG)}}))
					if connect.CodeOf(err) != connect.CodePermissionDenied {
						t.Fatal("unqualified actor prepared log policy", err)
					}
				}
				for _, policy := range []*pb.ManagedLogPolicy{{Version: 2, Level: pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG}, {Version: 1}, {Version: 1, Level: pb.ManagedLogLevel(255)}} {
					_, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(ordinaryToken, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: version.CurrentProfile, ExpectedCut: version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutLogPolicy{PutLogPolicy: policy}}}}}))
					if connect.CodeOf(err) != connect.CodeInvalidArgument {
						t.Fatal("unsupported log policy intent accepted", policy, err)
					}
				}
				unchanged := awaitCurrentLogSettings(t, ctx, controls[0], ordinaryToken, 0)
				if !proto.Equal(unchanged.Version.CurrentCut, version.CurrentCut) || unchanged.Desired != nil {
					t.Fatal("refused log intent changed committed state")
				}
			})
			review := prepare(t, version, intent(pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG))
			var original *pb.CurrentSecurityOriginalOutcome
			t.Run("one lost response recovers by status and preserves per member pending", func(t *testing.T) {
				var dispatches int
				var receivedStatus int
				var receivedErr error
				lossHTTP := &http.Client{Transport: currentWireTransport{roundTrip: func(request *http.Request) (*http.Response, error) {
					if request.URL.Path != graphv1connect.LanternSecurityServiceApplySecurityChangesProcedure {
						return nil, errors.New("unexpected request on log Apply response-loss transport")
					}
					dispatches++
					response, err := transport.Transport.RoundTrip(request)
					if err != nil {
						return nil, err
					}
					receivedStatus = response.StatusCode
					_, readErr := io.Copy(io.Discard, response.Body)
					receivedErr = errors.Join(readErr, response.Body.Close())
					return nil, errors.New("fixture lost completed log Apply response")
				}, closeIdle: func() {}}}
				lossControl := graphv1connect.NewLanternSecurityServiceClient(lossHTTP, servers[0].URL)
				if _, err := lossControl.ApplySecurityChanges(ctx, securityWireRequest(ordinaryToken, &pb.ApplySecurityChangesRequest{CurrentReview: review})); err == nil || dispatches != 1 || receivedStatus != http.StatusOK || receivedErr != nil {
					t.Fatal("actual Apply response was not lost exactly once", dispatches, receivedStatus, receivedErr, err)
				}
				original = awaitCurrentPublicOriginal(t, ctx, controls[0], ordinaryToken, review)
				if original.Disposition != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
					t.Fatal("log adoption not committed", original)
				}
				for i, control := range controls {
					if foreign := awaitCurrentPublicOriginal(t, ctx, control, ordinaryToken, review); !proto.Equal(original, foreign) {
						t.Fatal("member changed original log adoption result", i+1)
					}
					state := awaitCurrentLogSettings(t, ctx, control, ordinaryToken, 1)
					assertCurrentManagedLogSettings(t, state, uint32(i+1), pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG, 1, 0, pb.ManagedLogLevel_MANAGED_LOG_LEVEL_WARN)
					assertCurrentLogFilter(t, servingLoggers[i], slog.LevelWarn)
				}
				if dispatches != 1 {
					t.Fatal("status recovery replayed Apply", dispatches)
				}
			})
			t.Run("each resident owner applies its own committed generation", func(t *testing.T) {
				awaitCurrentLogOwnerReady(t, ctx, runtimes[0])
				for i, control := range controls {
					state := awaitCurrentLogSettings(t, ctx, control, ordinaryToken, 1)
					applied, effective := uint64(0), pb.ManagedLogLevel_MANAGED_LOG_LEVEL_WARN
					if i == 0 {
						applied, effective = 1, pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG
					}
					assertCurrentManagedLogSettings(t, state, uint32(i+1), pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG, 1, applied, effective)
				}
				for i, control := range controls {
					awaitCurrentLogOwnerReady(t, ctx, runtimes[i])
					state := awaitCurrentLogSettings(t, ctx, control, ordinaryToken, 1)
					assertCurrentManagedLogSettings(t, state, uint32(i+1), pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG, 1, 1, pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG)
					assertCurrentLogFilter(t, servingLoggers[i], slog.LevelDebug)
				}
			})
			t.Run("exact replay and stale cut cannot create another generation", func(t *testing.T) {
				replayed, err := controls[0].ApplySecurityChanges(ctx, securityWireRequest(ordinaryToken, &pb.ApplySecurityChangesRequest{CurrentReview: review}))
				if err != nil || !proto.Equal(replayed.Msg.GetCurrentResult().GetOriginal(), original) {
					t.Fatal("log replay changed retained original", replayed, err)
				}
				_, err = controls[0].PrepareSecurityChanges(ctx, securityWireRequest(ordinaryToken, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: version.CurrentProfile, ExpectedCut: version.CurrentCut, Changes: intent(pb.ManagedLogLevel_MANAGED_LOG_LEVEL_WARN)}}))
				if connect.CodeOf(err) != connect.CodeAborted {
					t.Fatal("stale log review cut was accepted", err)
				}
				state := awaitCurrentLogSettings(t, ctx, controls[0], ordinaryToken, 1)
				assertCurrentManagedLogSettings(t, state, 1, pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG, 1, 1, pb.ManagedLogLevel_MANAGED_LOG_LEVEL_DEBUG)
			})
			t.Run("rollback is a new committed generation", func(t *testing.T) {
				current := awaitCurrentLogSettings(t, ctx, controls[0], ordinaryToken, 1)
				rollback := prepare(t, current.Version, intent(pb.ManagedLogLevel_MANAGED_LOG_LEVEL_WARN))
				if proto.Equal(rollback.ChangeId, review.ChangeId) || bytes.Equal(rollback.IntentDigest, review.IntentDigest) {
					t.Fatal("rollback reused the original committed change")
				}
				// Dispatch once. Only status is used if the response is unresolved.
				_, _ = controls[0].ApplySecurityChanges(ctx, securityWireRequest(ordinaryToken, &pb.ApplySecurityChangesRequest{CurrentReview: rollback}))
				result := awaitCurrentPublicOriginal(t, ctx, controls[0], ordinaryToken, rollback)
				if result.Disposition != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED || proto.Equal(result.ResultingCut, original.ResultingCut) {
					t.Fatal("rollback did not commit a new cut", result)
				}
				for i, control := range controls {
					// Observe this member's committed successor before asking its
					// local owner to reconcile; Ready at an older cut is insufficient.
					_ = awaitCurrentLogSettings(t, ctx, control, ordinaryToken, 2)
					awaitCurrentLogOwnerReady(t, ctx, runtimes[i])
					state := awaitCurrentLogSettings(t, ctx, control, ordinaryToken, 2)
					assertCurrentManagedLogSettings(t, state, uint32(i+1), pb.ManagedLogLevel_MANAGED_LOG_LEVEL_WARN, 2, 2, pb.ManagedLogLevel_MANAGED_LOG_LEVEL_WARN)
					assertCurrentLogFilter(t, servingLoggers[i], slog.LevelWarn)
				}
				managedLogGeneration = 2
			})
		})
		readerToken := f.token(t, "reader", func(claims map[string]any) {
			claims["iat"] = time.Now().Add(-time.Minute).Unix()
			delete(claims, "auth_time")
		})
		managedSlowGeneration = exerciseCurrentSlowRPCPolicy(t, ctx, controls, runtimes, slowOwners, ordinaryToken, readerToken)
		if expandedOperationalProof {
			for _, node := range operationalNodes {
				node.startSecurity()
			}
		}
		if !enrolledReceiptCohort && operationalAcceptance == nil {
			managedRateGeneration = exerciseCurrentRatePolicy(t, ctx, controls, runtimes, rateOwners, ordinaryToken)
		}
	})
	runCase("full-cut and profile mismatch refuse before dispatch", func(t *testing.T) {
		current, err := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		changes := []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "never_installed"}}}}
		for _, edit := range []func(*pb.CurrentSemanticCut){
			func(c *pb.CurrentSemanticCut) { c.Sequence++ },
			func(c *pb.CurrentSemanticCut) { c.Previous[0] ^= 1 },
			func(c *pb.CurrentSemanticCut) { c.Projection[0] ^= 1 },
			func(c *pb.CurrentSemanticCut) { c.Frontier[0] ^= 1 },
			func(c *pb.CurrentSemanticCut) { c.Fences[0] ^= 1 },
			func(c *pb.CurrentSemanticCut) { c.Policy[0] ^= 1 },
		} {
			cut := proto.Clone(current.Msg.Version.CurrentCut).(*pb.CurrentSemanticCut)
			edit(cut)
			_, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: current.Msg.Version.CurrentProfile, ExpectedCut: cut, Changes: changes}}))
			if connect.CodeOf(err) != connect.CodeAborted {
				t.Fatal("partial cut accepted", err)
			}
		}
		profile := proto.Clone(current.Msg.Version.CurrentProfile).(*pb.CurrentAuthorityProfile)
		profile.Protocol[0] ^= 1
		_, err = controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: profile, ExpectedCut: current.Msg.Version.CurrentCut, Changes: changes}}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatal("foreign protocol accepted", err)
		}
		_, err = controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: current.Msg.Version.CurrentProfile, ExpectedCut: current.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_DeleteAssignment{DeleteAssignment: &pb.SecurityRoleAssignment{Identity: current.Msg.Identity, RoleId: "security_admin"}}}}}}))
		if err == nil {
			t.Fatal("last qualified admin removal accepted")
		}
		expansion, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: current.Msg.Version.CurrentProfile, ExpectedCut: current.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "blocked_admin", Rules: []*pb.SecurityRule{{Id: "allow", Permission: pb.SecurityPermission_SECURITY_PERMISSION_WRITE, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_SECURITY}}}}}}}}))
		if err != nil || expansion.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_REAUTHENTICATION {
			t.Fatal("typed Security write expansion did not require reauthentication", err)
		}
		after, err := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
		if err != nil || !proto.Equal(current.Msg.Version.CurrentCut, after.Msg.Version.CurrentCut) {
			t.Fatal("refused preparation changed cut", err)
		}
	})
	runCase("sdk and typed data response", func(t *testing.T) {
		sdk, e := client.NewLantern(servers[0].URL, client.WithHTTPClient(transport), client.WithAuthToken(token))
		if e != nil {
			t.Fatal(e)
		}
		defer func() { _ = sdk.Close() }()
		if _, e = sdk.GetCurrentPrincipal(ctx); e != nil {
			t.Fatal(e)
		}
		c := graphv1connect.NewLanternServiceClient(transport, servers[0].URL)
		if _, e = c.PutVertices(ctx, securityWireRequest(token, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "orders:a", Value: &pb.Vertex_String_{String_: "visible"}}, {Key: "orders:b", Value: &pb.Vertex_String_{String_: "second"}}, {Key: "orders:public:a", Value: &pb.Vertex_String_{String_: "reader-visible"}}}})); e != nil {
			t.Fatal(e)
		}
		got, e := c.GetVertices(ctx, securityWireRequest(token, &pb.GetVerticesRequest{Keys: []string{"orders:a", "orders:b"}}))
		if e != nil || len(got.Msg.Vertices) != 2 {
			t.Fatal("bounded batch", got, e)
		}
		if _, e = c.GetVertices(ctx, securityWireRequest(token, &pb.GetVerticesRequest{Keys: []string{"orders:a", "other:denied"}})); connect.CodeOf(e) != connect.CodePermissionDenied {
			t.Fatal("whole batch authority", e)
		}
		if !enrolledReceiptCohort {
			t.Run("stored Vertex materialization", func(t *testing.T) {
				const prefix = "orders:stored-vertex:"
				expires := timestamppb.New(time.Now().UTC().Add(time.Hour))
				expected := []*pb.Vertex{
					{Key: prefix + "a", Value: &pb.Vertex_String_{String_: "visible"}, Expiration: expires},
					{Key: prefix + "b", Value: &pb.Vertex_String_{String_: "second"}, Expiration: expires},
					{Key: prefix + "c", Value: &pb.Vertex_String_{String_: "last"}, Expiration: expires},
				}
				if _, err := c.PutVertices(ctx, securityWireRequest(token, &pb.PutVerticesRequest{Vertices: expected})); err != nil {
					t.Fatal("seed isolated stored query", err)
				}
				single, err := c.GetVertex(ctx, securityWireRequest(token, &pb.GetVertexRequest{Key: expected[0].GetKey()}))
				if err != nil || !proto.Equal(single.Msg.GetVertex(), expected[0]) {
					t.Fatal("qualified stored point read", single, err)
				}
				page, err := c.ScanVertices(ctx, securityWireRequest(token, &pb.ScanVerticesRequest{Prefix: prefix, Limit: 2}))
				if err != nil || len(page.Msg.GetVertices()) != 2 || !proto.Equal(page.Msg.GetVertices()[0], expected[0]) ||
					!proto.Equal(page.Msg.GetVertices()[1], expected[1]) || len(page.Msg.GetNextCursor()) == 0 {
					t.Fatal("qualified first stored page", page, err)
				}
				page, err = c.ScanVertices(ctx, securityWireRequest(token, &pb.ScanVerticesRequest{Prefix: prefix, Limit: 2, Cursor: page.Msg.GetNextCursor()}))
				if err != nil || len(page.Msg.GetVertices()) != 1 || !proto.Equal(page.Msg.GetVertices()[0], expected[2]) || len(page.Msg.GetNextCursor()) != 0 {
					t.Fatal("qualified final stored page", page, err)
				}
			})
			for _, mode := range []struct {
				name    string
				options []connect.ClientOption
				http    *http.Client
			}{{"h2-connect-proto", nil, transport}, {"h2-connect-json", []connect.ClientOption{connect.WithProtoJSON()}, transport}, {"h2-grpc", []connect.ClientOption{connect.WithGRPC()}, transport}, {"h2-grpc-web", []connect.ClientOption{connect.WithGRPCWeb()}, transport}, {"http1-connect-json", []connect.ClientOption{connect.WithProtoJSON()}, &http.Client{Transport: authIngressRoundTripper{http1Transport}}}} {
				t.Run("selected data "+mode.name, func(t *testing.T) {
					data := graphv1connect.NewLanternServiceClient(mode.http, servers[0].URL, mode.options...)
					response, err := data.GetVertices(ctx, securityWireRequest(token, &pb.GetVerticesRequest{Keys: []string{"orders:a", "orders:b"}}))
					if err != nil || len(response.Msg.Vertices) != 2 || len(response.Msg.Missing) != 0 {
						t.Fatal("selected data batch", response, err)
					}
					values := make(map[string]string, len(response.Msg.Vertices))
					for _, vertex := range response.Msg.Vertices {
						values[vertex.Key] = vertex.GetString_()
					}
					if len(values) != 2 || values["orders:a"] != "visible" || values["orders:b"] != "second" {
						t.Fatal("selected data response differs", response.Msg)
					}
					if _, err := data.GetVertices(ctx, securityWireRequest(token, &pb.GetVerticesRequest{Keys: []string{"orders:a", "other:denied"}})); connect.CodeOf(err) != connect.CodePermissionDenied {
						t.Fatal("selected data whole-batch refusal", err)
					}
				})
			}
		}
	})
	runCase("reader scoped read and no write grant", func(t *testing.T) {
		reader := f.token(t, "reader", func(c map[string]any) { c["iat"] = time.Now().Add(-time.Minute).Unix(); delete(c, "auth_time") })
		c := graphv1connect.NewLanternServiceClient(transport, servers[0].URL)
		if _, err := c.GetVertex(ctx, securityWireRequest(reader, &pb.GetVertexRequest{Key: "orders:public:a"})); err != nil {
			t.Fatal("reader exact grant", err)
		}
		for _, key := range []string{"orders:private:hidden", "other:denied"} {
			if _, err := c.GetVertex(ctx, securityWireRequest(reader, &pb.GetVertexRequest{Key: key})); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatal("reader ungranted prefix", err)
			}
		}
		if _, err := c.PutVertex(ctx, securityWireRequest(reader, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "orders:reader-write"}})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("reader gained write", err)
		}
	})
	runCase("global Edge mode shared across the current cohort", func(t *testing.T) {
		// Reuse the existing controlled three-member owners. The normal-build
		// configured-source family retains its frozen operation/acquisition plan.
		reader := f.token(t, "reader", func(claims map[string]any) {
			claims["iat"] = time.Now().Add(-time.Minute).Unix()
			delete(claims, "auth_time")
		})
		for i, control := range controls {
			policy, err := control.GetEdgePolicy(ctx, securityWireRequest(token, &pb.GetEdgePolicyRequest{}))
			if err != nil || policy.Msg.GetPolicy().GetMode() != pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_READ_READ {
				t.Fatal("cohort fresh RR mode", i+1, err)
			}
			data := graphv1connect.NewLanternServiceClient(transport, servers[i].URL)
			tail, head := fmt.Sprintf("orders:public:edge-mode:%d:tail", i+1), fmt.Sprintf("orders:public:edge-mode:%d:head", i+1)
			if _, err := data.PutVertices(ctx, securityWireRequest(token, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: tail}, {Key: head}}})); err != nil {
				t.Fatal("cohort Edge endpoint seed", i+1, err)
			}
			// Warm each member's read-only Role/admission/cache at RR before
			// changing only the global predicate, with the same caller token.
			if _, err := data.AddEdge(ctx, securityWireRequest(reader, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: 1}})); err != nil {
				t.Fatal("RR reader Edge mutation", i+1, err)
			}
		}
		current, err := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{
			Profile: current.Msg.Version.CurrentProfile, ExpectedCut: current.Msg.Version.CurrentCut,
			Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutEdgePolicy{PutEdgePolicy: &pb.SecurityEdgePolicy{Version: 1, Mode: pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_WRITE_WRITE}}}},
		}}))
		if err != nil || prepared.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_ORDINARY {
			t.Fatal("global Edge policy review", err)
		}
		review := prepared.Msg.CurrentReview
		// Exactly one dispatch; status recovers its retained original.
		_, _ = controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: review}))
		original := awaitCurrentPublicOriginal(t, ctx, controls[0], token, review)
		if original.Disposition != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
			t.Fatal("global Edge policy not applied", original)
		}
		for i, control := range controls {
			if observed := awaitCurrentPublicOriginal(t, ctx, control, token, review); !proto.Equal(observed, original) {
				t.Fatal("cohort global policy original changed", i+1)
			}
			policy, err := control.GetEdgePolicy(ctx, securityWireRequest(token, &pb.GetEdgePolicyRequest{}))
			if err != nil || policy.Msg.GetPolicy().GetMode() != pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_WRITE_WRITE {
				t.Fatal("cohort WW mode", i+1, err)
			}
			data := graphv1connect.NewLanternServiceClient(transport, servers[i].URL)
			edge := &pb.Edge{Tail: fmt.Sprintf("orders:public:edge-mode:%d:tail", i+1), Head: fmt.Sprintf("orders:public:edge-mode:%d:head", i+1), Weight: 2}
			if _, err := data.AddEdge(ctx, securityWireRequest(reader, &pb.AddEdgeRequest{Edge: edge})); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatal("old RR reader cache authorized WW edit", i+1, err)
			}
			if _, err := data.PutEdge(ctx, securityWireRequest(token, &pb.PutEdgeRequest{Edge: edge})); err != nil {
				t.Fatal("WW combined grants failed", i+1, err)
			}
		}
		managedEdgeMode = pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_WRITE_WRITE
	})
	runCase("machine data grants and management refusal", func(t *testing.T) {
		raw, e := os.ReadFile(filepath.Join(dir, "machine.token"))
		if e != nil {
			t.Fatal(e)
		}
		machine := string(raw)
		c := graphv1connect.NewLanternServiceClient(transport, servers[0].URL)
		if _, e := c.PutVertex(ctx, securityWireRequest(machine, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "orders:machine", Value: &pb.Vertex_String_{String_: "explicit grant"}}})); e != nil {
			t.Fatal("machine data write", e)
		}
		principal, e := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(machine, &pb.GetCurrentPrincipalRequest{}))
		if e != nil {
			t.Fatal("machine reference read", e)
		}
		_, e = controls[0].PrepareSecurityChanges(ctx, securityWireRequest(machine, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: principal.Msg.Version.CurrentProfile, ExpectedCut: principal.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_DeleteRole{DeleteRole: "reader"}}}}}))
		if connect.CodeOf(e) != connect.CodePermissionDenied {
			t.Fatal("machine management mutation", e)
		}
	})
	runCase("scoped receipt export and CDC cut invalidation", func(t *testing.T) {
		c := graphv1connect.NewLanternServiceClient(transport, servers[0].URL)
		cap, e := c.GetReceiptCapability(ctx, securityWireRequest(token, &pb.GetReceiptCapabilityRequest{}))
		if e != nil || !cap.Msg.GetEnabled() {
			t.Fatal("current receipt capability", e)
		}
		var epoch mutationreceipt.Epoch
		copy(epoch[:], cap.Msg.Policy.DeploymentEpoch)
		id, e := mutationreceipt.NewID(epoch, time.UnixMilli(int64(cap.Msg.ServerNowUnixMs)), [24]byte{17})
		if e != nil {
			t.Fatal(e)
		}
		request := &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "orders:receipt", Value: &pb.Vertex_String_{String_: "original"}}, ReceiptContext: &pb.MutationReceiptContext{Endpoint: cap.Msg.Endpoint, LogicalCallId: bytes.Repeat([]byte{17}, 16), OperationIds: [][]byte{id.Bytes()}}}
		put, e := c.PutVertex(ctx, securityWireRequest(token, request))
		if e != nil {
			t.Fatal("receipt write", e)
		}
		status, e := c.GetReceiptStatus(ctx, securityWireRequest(token, &pb.GetReceiptStatusRequest{OperationId: id.Bytes()}))
		if e != nil || status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
			t.Fatal("typed receipt disclosure", e)
		}
		replay, e := c.PutVertex(ctx, securityWireRequest(token, request))
		if e != nil || !proto.Equal(put.Msg, replay.Msg) {
			t.Fatal("original receipt replay", e)
		}
		snapshot, e := c.BackupSnapshot(ctx, securityWireRequest(token, &pb.BackupSnapshotRequest{VertexPrefix: "orders:"}))
		if e != nil {
			t.Fatal(e)
		}
		rows := 0
		for snapshot.Receive() {
			if v := snapshot.Msg().GetVertex(); v != nil {
				rows++
				if !strings.HasPrefix(v.Key, "orders:") {
					t.Fatal("export escaped scope")
				}
			}
		}
		if snapshot.Err() != nil || rows < 3 {
			t.Fatal("scoped export", rows, snapshot.Err())
		}
		changes := graphv1connect.NewLanternChangeServiceClient(transport, servers[0].URL)
		valueCtx, valueStop := context.WithTimeout(ctx, 3*time.Second)
		values, e := changes.WatchChanges(valueCtx, securityWireRequest(token, &pb.WatchChangesRequest{Prefix: "orders:", Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE}))
		if e != nil || !values.Receive() || !values.Msg().Bootstrap {
			valueStop()
			t.Fatal("value CDC bootstrap", e)
		}
		if _, e := c.PutVertex(ctx, securityWireRequest(token, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "orders:value-stream", Value: &pb.Vertex_String_{String_: "stream-value"}}})); e != nil {
			t.Fatal(e)
		}
		seenValue := false
		for values.Receive() {
			for _, item := range values.Msg().Invalidations {
				if item.GetVertexKey() == "orders:value-stream" && item.GetVertex().GetString_() == "stream-value" {
					seenValue = true
				}
			}
			if seenValue {
				break
			}
		}
		valueStop()
		_ = values.Close()
		if !seenValue {
			t.Fatal("typed value CDC response", values.Err())
		}
		page, e := c.ScanVertexKeys(ctx, securityWireRequest(token, &pb.ScanVertexKeysRequest{Prefix: "orders:", Limit: 1}))
		if e != nil || len(page.Msg.NextCursor) == 0 {
			t.Fatal("query cursor", e)
		}
		oldQueryCursor := append([]byte(nil), page.Msg.NextCursor...)
		streamCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		stream, e := changes.WatchChanges(streamCtx, securityWireRequest(token, &pb.WatchChangesRequest{Prefix: "orders:", Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
		if e != nil {
			t.Fatal(e)
		}
		defer func() { _ = stream.Close() }()
		if !stream.Receive() || !stream.Msg().Bootstrap || len(stream.Msg().Cursor) == 0 {
			t.Fatal("current CDC bootstrap", stream.Err())
		}
		cursor := bytes.Clone(stream.Msg().Cursor)
		principal, e := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
		if e != nil {
			t.Fatal(e)
		}
		prepared, e := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: principal.Msg.Version.CurrentProfile, ExpectedCut: principal.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "invalidate_cursor"}}}}}}))
		if e != nil {
			t.Fatal(e)
		}
		applied, e := controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: prepared.Msg.CurrentReview}))
		if e != nil || applied.Msg.GetCurrentResult().GetOriginal().GetDisposition() != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
			t.Fatal("cursor cut change", e)
		}
		for stream.Receive() {
			if len(stream.Msg().Invalidations) != 0 {
				t.Fatal("old stream published new scope data")
			}
		}
		if stream.Err() == nil {
			t.Fatal("old stream survived changed full cut")
		}
		resumed, e := changes.WatchChanges(ctx, securityWireRequest(token, &pb.WatchChangesRequest{Prefix: "orders:", Cursor: cursor, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
		if e == nil {
			for resumed.Receive() {
				t.Fatal("old cursor relabeled under fresh cut")
			}
			e = resumed.Err()
			_ = resumed.Close()
		}
		if e == nil {
			t.Fatal("old cursor accepted")
		}
		if _, e := c.ScanVertexKeys(ctx, securityWireRequest(token, &pb.ScanVertexKeysRequest{Prefix: "orders:", Limit: 1, Cursor: oldQueryCursor})); e == nil {
			t.Fatal("old query cursor relabeled under fresh cut")
		}
	})
	f.server = servers[0]
	runActiveExport := func() {
		t.Run("active export grant revocation", func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, "machine.token"))
			if err != nil {
				t.Fatal(err)
			}
			change := &pb.SecurityChange{Operation: &pb.SecurityChange_DeleteAssignment{DeleteAssignment: &pb.SecurityRoleAssignment{Identity: &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_MACHINE, MachineName: "public-worker"}, RoleId: "wire_data"}}}
			currentWireRevokeActiveExport(t, ctx, transport, servers[0].URL, controls[0], token, string(raw), change, &exportBoundary)
		})
	}
	if !enrolledReceiptCohort {
		runActiveExport()
	}

	if operationalAcceptance != nil {
		operationalAcceptance.Adopt(t)
	}

	runCase("operation-bound real Code approval", func(t *testing.T) {
		current, e := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
		if e != nil {
			t.Fatal(e)
		}
		change := &pb.SecurityChange{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "bob"}, RoleId: "security_admin"}}}
		prepared, e := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: current.Msg.Version.CurrentProfile, ExpectedCut: current.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{change}}}))
		if e != nil {
			t.Fatal(e)
		}
		if prepared.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_REAUTHENTICATION {
			t.Fatal("manage expansion lacked purpose requirement")
		}
		begin, e := controls[0].BeginSecurityChangeAuthorization(ctx, securityWireRequest(token, &pb.BeginSecurityChangeAuthorizationRequest{CurrentReview: prepared.Msg.CurrentReview}))
		if e != nil {
			t.Fatal(e)
		}
		target, e := url.Parse(begin.Msg.StartUrl)
		if e != nil {
			t.Fatal(e)
		}
		var start *http.Response
		currentBrowserDecisionRequest(t, "purpose navigation", func() {
			start = browserDo(t, f.browserRequest(t, http.MethodGet, target.RequestURI(), nil, ""))
			if start.StatusCode != http.StatusFound {
				t.Fatal("purpose navigation", start.StatusCode)
			}
		})
		path := f.browserCallbackPath(t, start, "admin", false)
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
		callback := browserDo(t, f.browserRequest(t, http.MethodGet, path, start.Cookies(), ""))
		if callback.StatusCode != http.StatusOK {
			t.Fatal("purpose Code completion", callback.StatusCode)
		}
		for _, cookie := range callback.Cookies() {
			if cookie.Name != "__Host-lantern-login" || cookie.Value != "" {
				t.Fatal("purpose callback changed session")
			}
		}
		var proof []byte
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, e := controls[0].GetSecurityChangeAuthorization(ctx, securityWireRequest(token, &pb.GetSecurityChangeAuthorizationRequest{CurrentProfile: prepared.Msg.CurrentReview.Profile, AuthorizationId: begin.Msg.AuthorizationId, AttemptAffinity: begin.Msg.AttemptAffinity}))
			if e != nil {
				t.Fatal("purpose read", e)
			}
			if status.Msg.State == pb.SecurityAuthorizationState_SECURITY_AUTHORIZATION_STATE_APPROVED {
				proof = status.Msg.AuthorizationProof
				break
			}
			if status.Msg.State != pb.SecurityAuthorizationState_SECURITY_AUTHORIZATION_STATE_PENDING || time.Now().After(deadline) {
				t.Fatal("purpose never became usable", status.Msg.State)
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(25 * time.Millisecond):
			}
		}
		if len(proof) != 32 {
			t.Fatal("incomplete purpose proof")
		}

		after, e := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
		if e != nil || !proto.Equal(after.Msg.Version.CurrentCut, current.Msg.Version.CurrentCut) {
			t.Fatal("purpose changed ordinary cut", e)
		}
		applied, e := controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: prepared.Msg.CurrentReview, AuthorizationProof: proof}))
		var original *pb.CurrentSecurityOriginalOutcome
		if e == nil {
			original = applied.Msg.GetCurrentResult().GetOriginal()
		}
		if original == nil {
			t.Log("post-Apply disclosure unavailable; retaining review and using status only", connect.CodeOf(e))
			original = awaitCurrentPublicOriginal(t, ctx, controls[0], token, prepared.Msg.CurrentReview)
		}
		if original.GetDisposition() != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
			t.Fatal("approved exact operation", original)
		}
		replay, e := controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: prepared.Msg.CurrentReview}))
		if e != nil || !proto.Equal(replay.Msg.GetCurrentResult().GetOriginal(), original) {
			t.Fatal("original retry demanded fresh purpose", e)
		}
		bob := f.token(t, "bob", func(c map[string]any) { c["iat"] = time.Now().Add(-time.Minute).Unix(); delete(c, "auth_time") })
		if _, e := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(bob, &pb.GetCurrentPrincipalRequest{})); e != nil {
			t.Fatal("new qualified administrator", e)
		}
		data := graphv1connect.NewLanternServiceClient(transport, servers[0].URL)
		if _, e := data.GetVertex(ctx, securityWireRequest(bob, &pb.GetVertexRequest{Key: "orders:a"})); connect.CodeOf(e) != connect.CodePermissionDenied {
			t.Fatal("security.manage implicitly granted data", e)
		}
	})
	runCase("browser Code one exchange and CSRF bootstrap", func(t *testing.T) {
		var start *http.Response
		currentBrowserDecisionRequest(t, "browser login start", func() {
			start = browserLoginStart(t, nil)
		})
		path := f.browserCallbackPath(t, start, "admin", false)
		beforeWrongNode := f.fetches.Load()
		f.server = servers[1]
		wrongNode := browserDo(t, f.browserRequest(t, http.MethodGet, path, start.Cookies(), ""))
		_ = wrongNode.Body.Close()
		if wrongNode.StatusCode == http.StatusSeeOther || f.fetches.Load() != beforeWrongNode {
			t.Fatal("foreign attempt exchanged Code")
		}
		f.server = servers[0]
		// Simulate an IdP round trip. This delay is not qualification: the
		// production Consume still checks its own native lower endpoint.
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
		callback := browserDo(t, f.browserRequest(t, http.MethodGet, path, start.Cookies(), ""))
		if callback.StatusCode != http.StatusSeeOther {
			body, _ := io.ReadAll(callback.Body)
			t.Fatalf("native callback %d: %s", callback.StatusCode, body)
		}
		var cookies []*http.Cookie
		for _, cookie := range callback.Cookies() {
			if cookie.Value != "" {
				cookies = append(cookies, cookie)
			}
		}
		if len(cookies) != 2 {
			t.Fatal("fresh session cookie missing", len(cookies))
		}
		session := browserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", cookies, ""))
		if session.StatusCode != http.StatusOK {
			t.Fatal("read-only CSRF bootstrap", session.StatusCode)
		}
		var current pb.BrowserSession
		raw, e := io.ReadAll(session.Body)
		if e != nil || protojson.Unmarshal(raw, &current) != nil || current.Principal.GetCsrfToken() == "" {
			t.Fatal("complete session response", e)
		}
		dataRequest := func() *http.Request {
			request := f.browserRequest(t, http.MethodPost, "/browser"+graphv1connect.LanternServiceGetVerticesProcedure, cookies, current.Principal.GetCsrfToken())
			body, err := protojson.Marshal(&pb.GetVerticesRequest{Keys: []string{"orders:a", "orders:b"}})
			if err != nil {
				t.Fatal(err)
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
			request.ContentLength = int64(len(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Connect-Protocol-Version", "1")
			return request
		}
		browserData := browserDo(t, dataRequest())
		browserBody, browserErr := io.ReadAll(browserData.Body)
		_ = browserData.Body.Close()
		var browserVertices pb.GetVerticesResponse
		if browserErr != nil || browserData.StatusCode != http.StatusOK || protojson.Unmarshal(browserBody, &browserVertices) != nil || len(browserVertices.Vertices) != 2 || len(browserVertices.Missing) != 0 {
			t.Fatal("browser selected data path", browserData.StatusCode, browserErr)
		}
		values := make(map[string]string, len(browserVertices.Vertices))
		for _, vertex := range browserVertices.Vertices {
			values[vertex.Key] = vertex.GetString_()
		}
		if len(values) != 2 || values["orders:a"] != "visible" || values["orders:b"] != "second" {
			t.Fatal("browser selected data response differs", &browserVertices)
		}
		wrongOrigin := dataRequest()
		wrongOrigin.Header.Set("Origin", "https://untrusted.example")
		refusedData := browserDo(t, wrongOrigin)
		refusedBody, refusedErr := io.ReadAll(refusedData.Body)
		_ = refusedData.Body.Close()
		var refusal struct {
			Code string `json:"code"`
		}
		if refusedErr != nil || refusedData.StatusCode != http.StatusForbidden || json.Unmarshal(refusedBody, &refusal) != nil || refusal.Code != "permission_denied" {
			t.Fatal("browser selected data origin refusal", refusedData.StatusCode, refusedErr)
		}
		// An enrolled, caught-up origin-free node accepts the established
		// session. The request carries the same exact cookie and origin.
		f.server = servers[2]
		deadline := time.Now().Add(15 * time.Second)
		for {
			observed := browserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", cookies, ""))
			if observed.StatusCode == http.StatusOK {
				break
			}
			_ = observed.Body.Close()
			if time.Now().After(deadline) {
				t.Fatal("session observer never became current", observed.StatusCode)
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
		// Orderly custody plus unchanged M/P/B volumes reopen the same member.
		// Pending login transactions remain process-owned.
		f.server = servers[1]
		pending := browserLoginStart(t, nil)
		oldAttempt := f.browserCallbackPath(t, pending, "admin", false)
		if operationalAcceptance != nil {
			operationalAcceptance.StageSearch(t)
		}
		servers[1].Close()
		workerStops[1]()
		if e := runtimes[1].Shutdown(); e != nil {
			t.Fatal("orderly floor custody", e)
		}
		if managedLogGeneration != 0 {
			// This is the existing controlled-source restart, not another normal
			// configured-source owner. Parse an actual conflicting env input.
			t.Setenv("LANTERN_LOG_LEVEL", "debug")
			startup, err := provider.NewConfig(os.Environ())
			if err != nil || startup.Observability.LogLevel != slog.LevelDebug || !startup.Observability.LogLevelFromEnvironment {
				t.Fatal("conflicting startup log environment was not loaded", err)
			}
			startupLogLevels[2] = startup.Observability.LogLevel
		}
		if managedSlowGeneration != 0 {
			t.Setenv("LANTERN_SLOW_RPC_THRESHOLD_MS", "9999")
		}
		if managedRateGeneration != 0 {
			t.Setenv("LANTERN_RATE_LIMIT_RPS", "42")
			t.Setenv("LANTERN_RATE_LIMIT_BURST", "64")
			startup, err := provider.NewConfig(os.Environ())
			if err != nil || startup.RateLimit.RPS != 42 || startup.RateLimit.Burst != 64 {
				t.Fatal("conflicting startup rate environment was not loaded", err)
			}
		}
		restartNode(2)
		last := len(runtimes) - 1
		runtimes[1], stops[1], servers[1], controls[1] = runtimes[last], stops[last], servers[last], controls[last]
		servingLoggers[1] = servingLoggers[last]
		slowOwners[1] = slowOwners[last]
		rateOwners[1] = rateOwners[last]
		operationalNodes[1], workerStops[1] = operationalNodes[last], workerStops[last]
		deadline = time.Now().Add(60 * time.Second)
		for !runtimes[1].Ready(ctx) {
			if time.Now().After(deadline) || ctx.Err() != nil {
				t.Fatal("intact resume failed fresh native qualification")
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
		if operationalAcceptance != nil {
			operationalAcceptance.AfterRestart(t, controls[1], operationalNodes[1], servers[1])
		}
		if managedEdgeMode != pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_UNSPECIFIED {
			t.Run("global Edge mode survives intact member restart", func(t *testing.T) {
				policy, err := controls[1].GetEdgePolicy(ctx, securityWireRequest(token, &pb.GetEdgePolicyRequest{}))
				if err != nil || policy.Msg.GetPolicy().GetMode() != managedEdgeMode {
					t.Fatal("restart replaced retained Edge mode", err)
				}
				reader := f.token(t, "reader", func(claims map[string]any) {
					claims["iat"] = time.Now().Add(-time.Minute).Unix()
					delete(claims, "auth_time")
				})
				data := graphv1connect.NewLanternServiceClient(transport, servers[1].URL)
				if _, err := data.AddEdge(ctx, securityWireRequest(reader, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "orders:public:edge-mode:2:tail", Head: "orders:public:edge-mode:2:head", Weight: 3}})); connect.CodeOf(err) != connect.CodePermissionDenied {
					t.Fatal("restarted member revived RR reader edit", err)
				}
			})
		}

		if managedLogGeneration != 0 {
			t.Run("managed log restart ignores conflicting environment", func(t *testing.T) {
				state := awaitCurrentLogSettings(t, ctx, controls[1], token, managedLogGeneration)
				assertCurrentManagedLogSettings(t, state, 2, pb.ManagedLogLevel_MANAGED_LOG_LEVEL_WARN, managedLogGeneration, managedLogGeneration, pb.ManagedLogLevel_MANAGED_LOG_LEVEL_WARN)
				assertCurrentLogFilter(t, servingLoggers[1], slog.LevelWarn)
				t.Logf("managed log restart recovery: member=%d desired_generation=%d applied_generation=%d effective_level=%s source=%s; conflicting startup DEBUG did not overwrite recovered policy", state.Member, state.DesiredGeneration, state.AppliedGeneration, state.EffectiveLevel, state.Source)
			})
		}
		if managedSlowGeneration != 0 {
			t.Run("managed slow RPC restart ignores conflicting environment", func(t *testing.T) {
				_, state := awaitCurrentOperationalSlowSettings(t, ctx, controls[1], token, managedSlowGeneration)
				actual := slowOwners[1].Snapshot()
				if state.AppliedGeneration != managedSlowGeneration || state.Effective.GetSlowRpc().GetThresholdMs() != 0 || actual.Generation != managedSlowGeneration || actual.Threshold != 0 {
					t.Fatal("restart replaced sys threshold with conflicting environment", state, actual)
				}
			})
		}
		if managedRateGeneration != 0 {
			t.Run("managed rate restart ignores conflicting environment", func(t *testing.T) {
				_, state := awaitCurrentOperationalRateSettings(t, ctx, controls[1], token, managedRateGeneration)
				actual := rateOwners[1].Snapshot()
				if state.AppliedGeneration != managedRateGeneration || state.Effective.GetRate().GetRps() != 0 || state.Effective.GetRate().GetBurst() != 0 || actual.Generation != managedRateGeneration || actual.Config.RPS != 0 || actual.Config.Burst != 0 || actual.Error != nil {
					t.Fatal("restart replaced sys rate pair with conflicting environment", state, actual)
				}
			})
		}
		f.server = servers[1]
		listed, e := controls[1].ListIssuers(ctx, securityWireRequest(token, &pb.ListIssuersRequest{Exact: futureIssuer}))
		if e != nil || len(listed.Msg.Issuers) != 0 {
			t.Fatal("unregistered Issuer appeared after restart", e)
		}
		beforeFutureToken := f.fetches.Load()
		futureToken := f.token(t, "admin", func(claims map[string]any) {
			claims["iss"], claims["aud"], claims["client_id"] = futureIssuer, "future-api", "future-client"
		})
		if _, e := controls[1].GetCurrentPrincipal(ctx, securityWireRequest(futureToken, &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(e) != connect.CodeUnauthenticated || f.fetches.Load() != beforeFutureToken {
			t.Fatal("unregistered Issuer gained authentication or reached metadata discovery", e)
		}
		beforeRestartCallback := f.fetches.Load()
		lostAttempt := browserDo(t, f.browserRequest(t, http.MethodGet, oldAttempt, pending.Cookies(), ""))
		_ = lostAttempt.Body.Close()
		if lostAttempt.StatusCode == http.StatusSeeOther || f.fetches.Load() != beforeRestartCallback {
			t.Fatal("restart revived old Code attempt")
		}
		resumed := browserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", cookies, ""))
		_ = resumed.Body.Close()
		if resumed.StatusCode != http.StatusOK {
			t.Fatal("intact resume lost installed session", resumed.StatusCode)
		}
		f.server = servers[0]
		before := f.fetches.Load()
		replay := browserDo(t, f.browserRequest(t, http.MethodGet, path, start.Cookies(), ""))
		if replay.StatusCode == http.StatusSeeOther || f.fetches.Load() != before {
			t.Fatal("Code callback replay reached IdP")
		}
		// A new explicit login replaces only the session present at its start.
		// The old cookies must not survive the fresh post-Apply publication.
		// The resumed voter can advance the exact control slot and invalidate
		// this target's earlier renewal. Keep the original restart deadline and
		// wait only for its current readiness before issuing the one login.
		for !runtimes[0].Ready(ctx) {
			if time.Now().After(deadline) || ctx.Err() != nil {
				t.Fatal("replacement login target lacks current authority")
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
		replacementStart := browserLoginStart(t, cookies)
		replacementPath := f.browserCallbackPath(t, replacementStart, "admin", false)
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
		replacement := browserDo(t, f.browserRequest(t, http.MethodGet, replacementPath, replacementStart.Cookies(), ""))
		if replacement.StatusCode != http.StatusSeeOther {
			t.Fatal("replacement callback", replacement.StatusCode)
		}
		oldSession := browserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", cookies, ""))
		_ = oldSession.Body.Close()
		if oldSession.StatusCode == http.StatusOK {
			t.Fatal("replaced session remained active")
		}
		cookies = nil
		for _, cookie := range replacement.Cookies() {
			if cookie.Value != "" {
				cookies = append(cookies, cookie)
			}
		}
		freshSession := browserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", cookies, ""))
		freshBody, e := io.ReadAll(freshSession.Body)
		_ = freshSession.Body.Close()
		if e != nil || freshSession.StatusCode != http.StatusOK || protojson.Unmarshal(freshBody, &current) != nil {
			t.Fatal("replacement fresh session", e)
		}
		revocationCalls := 0
		revoke := func() {
			revocationCalls++
			if revocationCalls != 1 {
				t.Fatal("browser proof repeated the existing logout operation")
			}
			logout := func(message *pb.CurrentLogoutRequest, csrf string) *pb.SessionRevocation {
				raw, e := protojson.Marshal(message)
				if e != nil {
					t.Fatal(e)
				}
				request := f.browserRequest(t, http.MethodPost, "/auth/logout", cookies, csrf)
				request.Body = io.NopCloser(bytes.NewReader(raw))
				request.ContentLength = int64(len(raw))
				request.Header.Set("Content-Type", "application/json")
				response := browserDo(t, request)
				body, e := io.ReadAll(response.Body)
				if csrf == "" {
					if response.StatusCode == http.StatusOK || len(response.Cookies()) != 0 {
						t.Fatal("GET bootstrap became mutation proof")
					}
					return nil
				}
				var result pb.SessionRevocation
				if e != nil || response.StatusCode != http.StatusOK || protojson.Unmarshal(body, &result) != nil {
					t.Fatalf("logout response %d %v: %s", response.StatusCode, e, body)
				}
				return &result
			}
			logout(&pb.CurrentLogoutRequest{Profile: current.CurrentProfile, PrepareOnly: true}, "")
			prepared := logout(&pb.CurrentLogoutRequest{Profile: current.CurrentProfile, PrepareOnly: true}, current.Principal.CsrfToken)
			if prepared.CurrentReview == nil || prepared.LocalCookieCleared {
				t.Fatal("logout preparation lost retained ID")
			}
			// Retained before the single dispatch; successful local deletion must
			// not disclose a protected cluster outcome via the revoked cookie.
			retained := proto.Clone(prepared.CurrentReview).(*pb.CurrentSessionRevocationReview)
			revoked := logout(&pb.CurrentLogoutRequest{Profile: current.CurrentProfile, Review: retained}, current.Principal.CsrfToken)
			if !revoked.LocalCookieCleared || revoked.CurrentResult != nil {
				t.Fatal("self-revoked admission disclosed cluster original")
			}
			if after := browserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", cookies, "")); after.StatusCode == http.StatusOK {
				t.Fatal("revoked session retained current authorization")
			}
		}
		if adminBrowser {
			beforeGeneration := managedLogGeneration
			if adminScenario == currentAdminBrowserOperationalSlow {
				beforeGeneration = managedSlowGeneration
			}
			generation := runCurrentAdminBrowser(t, ctx, servers[0], http1Transport, cookies, revoke)
			if revocationCalls != 1 || generation != beforeGeneration+1 {
				t.Fatal("browser proof did not perform exactly one selected settings update and the existing logout", revocationCalls, beforeGeneration, generation)
			}
			if adminScenario == currentAdminBrowserOperationalSlow {
				managedSlowGeneration = generation
			} else {
				managedLogGeneration = generation
			}
		} else {
			revoke()
		}
	})
	runCase("original stop observation remains separate from Apply", func(t *testing.T) {
		if ordinaryReview == nil {
			t.Fatal("missing original review")
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			status, err := controls[0].GetSecurityChangeStatus(ctx, securityWireRequest(token, &pb.GetSecurityChangeStatusRequest{CurrentProfile: ordinaryReview.Profile, CurrentChangeId: ordinaryReview.ChangeId, CurrentIntentDigest: ordinaryReview.IntentDigest}))
			if err == nil && status.Msg.CurrentResult.GetStopObservation() == pb.CurrentAuthorizationStopObservation_CURRENT_AUTHORIZATION_STOP_OBSERVATION_OLD_CUT_NEW_AUTHORIZATIONS_STOPPED {
				if status.Msg.CurrentResult.GetOriginal().GetDisposition() != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
					t.Fatal("stop observation changed original")
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("native lower-bound stop observation", err)
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
	runCase("stale administrator cannot consume retained new work", func(t *testing.T) {
		current, err := controls[0].GetCurrentPrincipal(ctx, securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: current.Msg.Version.CurrentProfile, ExpectedCut: current.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "stale_admin_never_installed"}}}}}}))
		if err != nil {
			t.Fatal(err)
		}
		logBefore := awaitCurrentLogSettings(t, ctx, controls[0], token, managedLogGeneration)
		logReview, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: current.Msg.Version.CurrentProfile, ExpectedCut: current.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutLogPolicy{PutLogPolicy: &pb.ManagedLogPolicy{Version: 1, Level: pb.ManagedLogLevel_MANAGED_LOG_LEVEL_ERROR}}}}}}))
		if err != nil || logReview.Msg.CurrentReview == nil || logReview.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_ORDINARY {
			t.Fatal("prepare retained log review before administrator revocation", err)
		}
		bob := f.token(t, "bob", func(c map[string]any) { c["iat"] = time.Now().Add(-time.Minute).Unix(); delete(c, "auth_time") })
		revoke, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(bob, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: current.Msg.Version.CurrentProfile, ExpectedCut: current.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_DeleteAssignment{DeleteAssignment: &pb.SecurityRoleAssignment{Identity: current.Msg.Identity, RoleId: "security_admin"}}}}}}))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = controls[0].ApplySecurityChanges(ctx, securityWireRequest(bob, &pb.ApplySecurityChangesRequest{CurrentReview: revoke.Msg.CurrentReview}))
		revocationOriginal := awaitCurrentPublicOriginal(t, ctx, controls[0], bob, revoke.Msg.CurrentReview)
		if revocationOriginal.Disposition != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
			t.Fatal("restrictive control Apply", revocationOriginal)
		}
		if _, err := controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: prepared.Msg.CurrentReview})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("stale admin consumed new H", err)
		}
		if _, err := controls[0].GetLogSettings(ctx, securityWireRequest(token, &pb.GetLogSettingsRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("revoked administrator disclosed managed log settings", err)
		}
		if _, err := controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: logReview.Msg.CurrentReview})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("revoked administrator consumed the retained log review", err)
		}
		logAfter := awaitCurrentLogSettings(t, ctx, controls[0], bob, logBefore.DesiredGeneration)
		if !proto.Equal(logAfter.Desired, logBefore.Desired) || logAfter.EffectiveLevel != logBefore.EffectiveLevel || logAfter.Source != logBefore.Source || logAfter.AppliedGeneration != logBefore.AppliedGeneration || !proto.Equal(logAfter.Version.CurrentCut, revocationOriginal.ResultingCut) {
			t.Fatal("refused revoked administrator changed managed log state or committed another cut")
		}
		roles, err := controls[0].ListRoles(ctx, securityWireRequest(bob, &pb.ListRolesRequest{Exact: "stale_admin_never_installed"}))
		if err != nil || len(roles.Msg.Roles) != 0 {
			t.Fatal("stale admin changed policy", err)
		}
	})
	runCase("public authorization stops after quorum loss", func(t *testing.T) {
		stops[1]()
		stops[2]()
		deadline := time.Now().Add(20 * time.Second)
		for runtimes[0].Ready(ctx) {
			if time.Now().After(deadline) {
				t.Fatal("native renewal survived missing quorum")
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
		c := graphv1connect.NewLanternServiceClient(transport, servers[0].URL)
		if response, e := c.GetVertex(ctx, securityWireRequest(token, &pb.GetVertexRequest{Key: "orders:a"})); e == nil || response != nil {
			t.Fatal("isolated public node authorized new data read")
		}
		caps, e := controls[0].GetAuthCapabilities(ctx, connect.NewRequest(&pb.GetAuthCapabilitiesRequest{}))
		if e != nil || caps.Msg.Mode != pb.AuthMode_AUTH_MODE_OIDC || caps.Msg.Ready || caps.Msg.ProtocolVersion != 2 {
			t.Fatal("unavailable current became OFF", e)
		}
	})

	if receiptCohort != nil {
		runActiveExport()
		t.Run("source acquisition budget", func(t *testing.T) {
			// Stop all owners before recording counters. No lossy trace queue is
			// used to infer writes and no normal owner is restarted for export.
			for i := range receiptCohort.nodes {
				servers[i].Close()
				workerStops[i]()
				if err := dataOwners[i+1].Close(); err != nil {
					t.Fatal("close the selected Receipt data owner", i+1, err)
				}
				stops[i]()
			}
			var attempts, writes uint64
			var acquisitions []struct {
				phase  string
				node   int
				counts decisiontrace.AcquisitionCounts
			}
			for i, counts := range initializationCounts {
				acquisitions = append(acquisitions, struct {
					phase  string
					node   int
					counts decisiontrace.AcquisitionCounts
				}{"init", i + 1, counts})
			}
			for i, runtime := range runtimes {
				acquisitions = append(acquisitions, struct {
					phase  string
					node   int
					counts decisiontrace.AcquisitionCounts
				}{"resume", i + 1, runtime.TimeAcquisitionCounts()})
			}
			for _, acquisition := range acquisitions {
				c := acquisition.counts
				t.Logf("source_acquisition phase=%s node=%d attempts=%d writes=%d installations=%d in_flight=%t failed=%t denied=%t", acquisition.phase, acquisition.node, c.Attempts, c.Writes, c.Installations, c.InFlight, c.Failed, c.Denied)
				if c.Attempts == 0 || c.Writes == 0 || c.Installations == 0 || c.Installations > c.Writes || c.Writes > c.Attempts || c.InFlight || c.Failed || c.Denied {
					t.Fatal("incomplete configured-source acquisition", acquisition.phase, acquisition.node)
				}
				attempts += c.Attempts
				writes += c.Writes
			}
			if len(initializationCounts) != 3 || len(runtimes) != 3 || len(acquisitions) != 6 || attempts > 12 || writes > 12 {
				t.Fatal("configured-source family exceeded frozen acquisition budget", attempts, writes)
			}
		})
	}

}

func currentBrowserDecisionWindow(name string) *decisiontrace.Capture {
	switch name {
	case "purpose navigation", "browser login start":
		return decisiontrace.Start(512)
	default:
		return nil
	}
}

func currentBrowserDecisionRequest(t *testing.T, name string, body func()) {
	t.Helper()
	selected := name == "purpose navigation" || name == "browser login start"
	capture := currentBrowserDecisionWindow(name)
	if selected && capture == nil {
		t.Fatal("browser diagnostic capture already owned")
	}
	returned := false
	if capture != nil {
		defer func() {
			capture.Stop()
			events, dropped := capture.Drain()
			if returned && !t.Failed() {
				return
			}
			t.Logf("current_browser_decisions events=%d dropped=%d complete=%t; missing events do not prove nonexecution", len(events), dropped, dropped == 0)
			for _, event := range events {
				raw, err := json.Marshal(event)
				if err != nil {
					t.Log("browser diagnostic encoding failed")
					continue
				}
				t.Logf("current_browser_observation=%s", raw)
			}
		}()
	}
	body()
	returned = true
}

func TestCurrentBrowserDecisionWindowScopeAndRelease(t *testing.T) {
	const abortedChild = "current-browser-decision-abort"
	if os.Args[len(os.Args)-1] == abortedChild {
		defer func() {
			capture := decisiontrace.Start(64)
			if capture == nil {
				t.Error("aborted request retained startup capture")
				return
			}
			capture.Stop()
			t.Log("aborted request released startup capture")
		}()
		currentBrowserDecisionRequest(t, "purpose navigation", func() {
			if t.Failed() {
				t.Fatal("aborted body was already marked failed")
			}
			decisiontrace.Emit(decisiontrace.Event{Kind: "browser_decision", Stage: "purpose_start", Reason: "aborted_test_body"})
			runtime.Goexit()
		})
		t.Fatal("aborted request returned")
	}
	if capture := currentBrowserDecisionWindow("ordinary review apply foreign status"); capture != nil {
		capture.Stop()
		t.Fatal("unrelated case acquired browser capture")
	}
	startup := func() {
		capture := decisiontrace.Start(64)
		if capture == nil {
			t.Fatal("request retained startup capture")
		}
		capture.Stop()
	}
	for range 6 {
		startup()
	}
	for _, name := range []string{"purpose navigation", "browser login start"} {
		currentBrowserDecisionRequest(t, name, func() {
			if !decisiontrace.Enabled() {
				t.Fatal("selected case has no capture")
			}
		})
		if decisiontrace.Enabled() {
			t.Fatal("completed case retained capture")
		}
		startup()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCurrentBrowserDecisionWindowScopeAndRelease$", "-test.v", "--", abortedChild)
	output, err := command.CombinedOutput()
	if err == nil || ctx.Err() != nil {
		t.Fatal("aborted child did not fail at its body", err, ctx.Err())
	}
	for _, marker := range []string{"current_browser_decisions events=1 dropped=0 complete=true", `"reason":"aborted_test_body"`, "aborted request released startup capture"} {
		if !bytes.Contains(output, []byte(marker)) {
			t.Fatalf("aborted body lost diagnostic or released ownership: %q", marker)
		}
	}
}

// Separate SDK seam selection reuses the production constructor without
// repeating the container recovery campaign. Every SDK trusts this fixture CA,
// not a global certificate bypass.
func runCurrentPublicSDK4(t *testing.T, s *httptest.Server, token, ca string) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("go", func(t *testing.T) {
		capture := decisiontrace.Start(512)
		if capture == nil {
			t.Fatal("native SDK4 diagnostic capture already owned")
		}
		defer func() {
			capture.Stop()
			events, dropped := capture.Drain()
			if !t.Failed() {
				return
			}
			t.Logf("native SDK4 diagnostic events=%d dropped=%d; missing events do not prove nonexecution; pre-capture native owners may have object=0", len(events), dropped)
			for _, event := range events {
				raw, err := json.Marshal(event)
				if err != nil {
					t.Log("native SDK4 diagnostic encoding failed")
					continue
				}
				t.Logf("native_sdk4_observation=%s", raw)
			}
		}()
		httpClient := *s.Client()
		httpClient.Transport = currentSDK4RoundTripper{next: httpClient.Transport}
		sdk, err := client.NewLantern(s.URL, client.WithHTTPClient(&httpClient), client.WithAuthToken(token))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sdk.Close() }()
		if _, err := sdk.GetCurrentPrincipal(t.Context()); err != nil {
			t.Fatal(err)
		}
		if id, err := sdk.GetCurrentUserID(t.Context()); err != nil || id == nil || *id != "11111111111111111111111111111111" {
			t.Fatal("Go current user_id", err)
		}
		ctx := t.Context()
		capability, err := sdk.GetReceiptCapability(ctx)
		if err != nil {
			t.Fatal(err)
		}
		identity, err := sdk.NewGraphMutationReceiptContext(capability, 3)
		if err != nil {
			t.Fatal(err)
		}
		id, err := sdk.NewContribID()
		if err != nil {
			t.Fatal(err)
		}
		vertices := []client.VertexInput{{Key: "orders:mixed:a", Value: "record"}, {Key: "orders:mixed:b", Value: "target"}}
		edges := []client.EdgeAddReceiptInput{{Edge: client.EdgeInput{Tail: "orders:mixed:a", Head: "orders:mixed:b", Weight: 2}, ContribID: id}}
		result, err := sdk.MutateGraph(ctx, vertices, edges, identity)
		if err != nil || len(result.Vertices) != 2 || len(result.Edges) != 1 || result.Edges[0].EffectiveWeight != 2 {
			t.Fatal(result, err)
		}
		repeated, err := sdk.MutateGraph(ctx, vertices, edges, identity)
		if err != nil || len(repeated.Edges) != 1 || repeated.Edges[0] != result.Edges[0] {
			t.Fatal(repeated, err)
		}
	})
	t.Run("CLI self ID and authentication failure", func(t *testing.T) {
		binary := buildLanternCLI(t)
		for _, credential := range []string{token, "invalid-fixture-credential"} {
			t.Setenv("LANTERN_TOKEN", credential)
			stdout, stderr, code := runLanternCLI(t, binary, strings.TrimPrefix(s.URL, "https://"), "--tls", "--tls-ca", ca, "whoami")
			if credential != token {
				if code != 2 || stdout != "" {
					t.Fatal("CLI authentication failure disclosed ID", code)
				}
				continue
			}
			var response struct {
				UserID *string `json:"user_id"`
			}
			if code != 0 || json.Unmarshal([]byte(stdout), &response) != nil || response.UserID == nil || *response.UserID != "11111111111111111111111111111111" {
				t.Fatal("CLI current user_id", code, stderr)
			}
		}
	})
	t.Run("MCP backend self ID and authentication failure", func(t *testing.T) {
		for _, credential := range []string{token, "invalid-fixture-credential"} {
			sdk, err := client.NewLantern(s.URL, client.WithHTTPClient(s.Client()), client.WithAuthToken(credential))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sdk.Close() })
			session, ctx := newMCPClientSession(t, sdk)
			response, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "current_user", Arguments: map[string]any{}})
			if err != nil {
				t.Fatal(err)
			}
			if credential != token {
				if !response.IsError {
					t.Fatal("MCP authentication failure disclosed ID")
				}
				continue
			}
			var value struct {
				UserID *string `json:"user_id"`
			}
			decodeMCP(t, response, &value)
			if response.IsError || value.UserID == nil || *value.UserID != "11111111111111111111111111111111" {
				t.Fatal("MCP backend current user_id")
			}
		}
	})
	module := func(path string) string { raw, _ := json.Marshal(filepath.Join(root, path)); return string(raw) }
	script := `import {readFileSync} from "node:fs";
import {connectSecurity,currentSecurityVersionBinding,CurrentSecurityProgress} from ` + module("sdks/node/src/index.ts") + `;
import {SecurityManagementController,SecurityChangeRecovery} from ` + module("admin/app/lib/client/usecase/security/security-management.ts") + `;
import {securityRecoveryOwner} from ` + module("admin/app/lib/client/usecase/security/security-change-recovery.ts") + `;
const c=connectSecurity(process.env.LANTERN_CURRENT_WIRE_URL,{token:process.env.LANTERN_CURRENT_WIRE_CREDENTIAL,transportOptions:{nodeOptions:{ca:readFileSync(process.env.LANTERN_CURRENT_WIRE_CA)}}});
const principal=await c.getCurrentPrincipal({});currentSecurityVersionBinding(principal.version);
if(principal.userId!=="11111111111111111111111111111111" || await c.getCurrentUserId()!==principal.userId)throw new Error("Node/Admin current user_id mismatch");
let dispatches=0,preparations=0,statuses=0;
const port={roles:(cursor,signal)=>c.listRoles({cursor},{signal}),prepare:(currentReview,signal)=>{preparations++;return c.prepareSecurityChanges({currentReview},{signal});},apply:async(request,signal)=>{dispatches++;await c.applySecurityChanges(request,{signal});throw new Error("fixture response lost after actual Apply");},status:async(review,signal)=>{statuses++;return (await c.getSecurityChangeStatus({currentProfile:review.profile,currentChangeId:review.changeId,currentIntentDigest:review.intentDigest},{signal})).currentResult;},invocationRejected:()=>undefined,failure:()=>"unavailable"};
let retainedBytes=null;const storage={read:()=>retainedBytes,replace:value=>{retainedBytes=value;}};
const recovery=new SecurityChangeRecovery(storage);const owner=securityRecoveryOwner(safeGateway(),principal);
function safeGateway(){return process.env.LANTERN_CURRENT_WIRE_URL;}
const controller=new SecurityManagementController(port,"roles",new AbortController().signal,recovery,owner);
await controller.load();if(controller.getSnapshot().phase!=="ready")throw new Error("Admin full version not loaded");
await controller.review("ordinary",[{$typeName:"graph.v1.SecurityChange",operation:{case:"putRole",value:{$typeName:"graph.v1.SecurityRole",id:"native_sdk_admin",name:"current",rules:[],envOwned:false}}}]);
if(controller.getSnapshot().review?.approval!=="ordinary")throw new Error("Admin exact review unavailable");
await controller.apply();if(dispatches!==1||controller.getSnapshot().mutation!=="unconfirmed"||!recovery.read(owner))throw new Error("ambiguous original not retained");
const original=recovery.read(owner).review;controller.dispose();
const restored=new SecurityChangeRecovery(storage);
if(restored.read(securityRecoveryOwner(safeGateway()+"/other",principal)))throw new Error("Admin selected another gateway's history");
const replacement=new SecurityManagementController(port,"roles",new AbortController().signal,restored,owner);
await replacement.load();if(replacement.getSnapshot().mutation!=="unconfirmed")throw new Error("Admin replacement lost original");
if(preparations!==1||dispatches!==1||statuses!==0)throw new Error("Admin restoration dispatched work");
await replacement.checkStatus();if(replacement.getSnapshot().result?.progress!==CurrentSecurityProgress.APPLIED)throw new Error("Admin original status not reconciled");
if(JSON.stringify(restored.read(owner).review,(key,value)=>typeof value==="bigint"?String(value):value)!==JSON.stringify(original,(key,value)=>typeof value==="bigint"?String(value):value))throw new Error("Admin original changed during recovery");
replacement.dispose();
const cached=new SecurityManagementController(port,"roles",new AbortController().signal,new SecurityChangeRecovery(storage),owner);
await cached.load();if(cached.getSnapshot().mutation!=="unconfirmed")throw new Error("cached terminal bypassed fresh original status");
await cached.checkStatus();if(cached.getSnapshot().result?.progress!==CurrentSecurityProgress.APPLIED||dispatches!==1||preparations!==1||statuses!==2)throw new Error("Admin replayed mutation or skipped fresh status");cached.dispose();
console.log("Node/Admin current native wire: PASS");process.exit(0);
`
	file := filepath.Join(t.TempDir(), "current-node-admin.ts")
	if err := os.WriteFile(file, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	for _, language := range []string{"bun", "dart", "cargo"} {
		t.Run(language, func(t *testing.T) {
			binary, err := exec.LookPath(language)
			if err != nil {
				t.Fatal("required SDK tool missing", language)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			var cmd *exec.Cmd
			switch language {
			case "bun":
				cmd = exec.CommandContext(ctx, binary, "run", file)
				cmd.Dir = filepath.Join(root, "admin")
			case "dart":
				cmd = exec.CommandContext(ctx, binary, "test", "--reporter=json", "integration_test/current_security_test.dart")
				cmd.Dir = filepath.Join(root, "sdks/dart")
			case "cargo":
				cmd = exec.CommandContext(ctx, binary, "test", "--locked", "--lib", "security::tests::real_public_current_wire", "--", "--ignored", "--exact")
				cmd.Dir = filepath.Join(root, "sdks/rust")
			}
			cmd.Env = append(os.Environ(), "LANTERN_CURRENT_WIRE_URL="+s.URL, "LANTERN_CURRENT_WIRE_CA="+ca, "LANTERN_CURRENT_WIRE_CREDENTIAL="+token)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s native current wire: %v\n%s", language, err, out)
			}
			if !currentSDKExecuted(language, out) {
				t.Fatalf("%s required current wire case missing, skipped or unsuccessful\n%s", language, out)
			}
			t.Logf("%s native public current wire: PASS", language)
		})
	}
}

// Only this diagnostic fixture wraps transport. It retains the exact caller
// context, body, TLS transport and response; no retry or timeout is introduced.
type currentSDK4RoundTripper struct{ next http.RoundTripper }

func (r currentSDK4RoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	stage := "other"
	switch request.URL.Path {
	case graphv1connect.LanternSecurityServiceGetCurrentPrincipalProcedure:
		stage = "principal"
	case graphv1connect.LanternServiceGetReceiptCapabilityProcedure:
		stage = "receipt_capability"
	case graphv1connect.LanternServiceMutateGraphProcedure:
		stage = "mutate_graph"
	}
	deadline, hasDeadline := request.Context().Deadline()
	var remaining int64
	if hasDeadline {
		remaining = int64(time.Until(deadline))
	}
	event := decisiontrace.Event{Kind: "sdk4_rpc", Object: decisiontrace.NextID(),
		Stage: stage, Reason: "start", HasDeadline: hasDeadline, DeadlineLeft: remaining}
	decisiontrace.Emit(event)
	started := time.Now()
	response, err := r.next.RoundTrip(request)
	event.Elapsed = int64(time.Since(started))
	event.Reason = "transport_error"
	if response != nil {
		event.HTTPStatus = response.StatusCode
		event.Reason = "headers"
	}
	decisiontrace.Emit(event)
	return response, err
}

func (r currentSDK4RoundTripper) CloseIdleConnections() {
	if closer, ok := r.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func TestCurrentSDK4DiagnosticTransportPreservesRequest(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			capture := decisiontrace.Start(4)
			if capture == nil {
				t.Fatal("diagnostic capture already owned")
			}
			defer capture.Stop()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			request := httptest.NewRequest(http.MethodPost, "https://private.invalid"+graphv1connect.LanternServiceMutateGraphProcedure+"?code=private_code", strings.NewReader("private_payload")).WithContext(ctx)
			request.Header.Set("Authorization", "private_credential")
			request.Header.Set("Cookie", "private_cookie")
			response := &http.Response{StatusCode: http.StatusOK}
			var failure error
			if failed {
				response = nil
				failure = errors.New("private_transport_error")
			}
			calls, closes := 0, 0
			transport := currentSDK4RoundTripper{next: currentWireTransport{roundTrip: func(got *http.Request) (*http.Response, error) {
				calls++
				if got != request || got.Context() != ctx {
					t.Fatal("diagnostic changed request or caller context")
				}
				return response, failure
			}, closeIdle: func() { closes++ }}}
			got, err := transport.RoundTrip(request)
			(&http.Client{Transport: transport}).CloseIdleConnections()
			if calls != 1 || closes != 1 || got != response || err != failure {
				t.Fatal("diagnostic retried or changed response", calls)
			}
			events, dropped := capture.Drain()
			if dropped != 0 || len(events) != 2 || events[0].Object != events[1].Object || events[0].Stage != "mutate_graph" || !events[0].HasDeadline || events[0].DeadlineLeft <= 0 || events[0].DeadlineLeft > int64(3*time.Second) {
				t.Fatal("invalid caller deadline evidence", events, dropped)
			}
			raw, err := json.Marshal(events)
			if err != nil || strings.Contains(string(raw), "private_") || strings.Contains(string(raw), "private.invalid") {
				t.Fatal("diagnostic disclosed request or arbitrary error data")
			}
		})
	}
}

// Child exit zero is insufficient: a filtered/skipped SDK test must not
// authorize the mandatory native qualification receipt.
func currentSDKExecuted(language string, output []byte) bool {
	if language != "dart" {
		marker := map[string]string{"bun": "Node/Admin current native wire: PASS", "cargo": "test security::tests::real_public_current_wire ... ok"}[language]
		if marker == "" {
			return false
		}
		count := 0
		for _, line := range strings.Split(string(output), "\n") {
			if strings.TrimSpace(line) == marker {
				count++
			}
		}
		return count == 1
	}
	selected, starts, passes, finished := -1, 0, 0, false
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var event struct {
			Type string `json:"type"`
			Test struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
			} `json:"test"`
			TestID  int    `json:"testID"`
			Result  string `json:"result"`
			Skipped bool   `json:"skipped"`
			Success *bool  `json:"success"`
		}
		if err := decoder.Decode(&event); err == io.EOF {
			break
		} else if err != nil {
			return false
		}
		if finished {
			return false
		}
		switch event.Type {
		case "error":
			return false
		case "testStart":
			if event.Test.Name == "current native public binding over authenticated TLS" {
				starts++
				selected = event.Test.ID
			}
		case "testDone":
			if event.Skipped || event.Result != "success" {
				return false
			}
			if event.TestID == selected {
				passes++
			}
		case "done":
			if finished || event.Success == nil || !*event.Success {
				return false
			}
			finished = true
		}
	}
	return starts == 1 && passes == 1 && finished
}

func TestCurrentSDKExecutionEvidence(t *testing.T) {
	dart := "{\"type\":\"testStart\",\"test\":{\"id\":1,\"name\":\"current native public binding over authenticated TLS\"}}\n" +
		"{\"type\":\"testDone\",\"testID\":1,\"result\":\"success\",\"skipped\":false}\n{\"type\":\"done\",\"success\":true}\n"
	for _, tc := range []struct {
		name, language, output string
		want                   bool
	}{
		{"node complete", "bun", "Node/Admin current native wire: PASS\n", true},
		{"node absent", "bun", "", false},
		{"rust exact", "cargo", "test security::tests::real_public_current_wire ... ok\n", true},
		{"rust zero", "cargo", "test result: ok. 0 passed; 0 failed", false},
		{"rust ignored", "cargo", "test security::tests::real_public_current_wire ... ignored\n", false},
		{"dart complete", "dart", dart, true},
		{"dart skipped", "dart", strings.Replace(dart, `"skipped":false`, `"skipped":true`, 1), false},
		{"dart wrong test", "dart", strings.Replace(dart, "current native public binding", "unrelated binding", 1), false},
		{"dart missing completion", "dart", strings.Split(dart, `{"type":"done"`)[0], false},
		{"dart failure", "dart", strings.Replace(dart, `"success":true`, `"success":false`, 1), false},
		{"dart zero", "dart", `{"type":"done","success":true}`, false},
		{"dart malformed", "dart", "All tests passed!", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := currentSDKExecuted(tc.language, []byte(tc.output)); got != tc.want {
				t.Fatalf("evidence acceptance=%v, want %v", got, tc.want)
			}
		})
	}
}

func assertCurrentLogFilter(t *testing.T, logger *slog.Logger, minimum slog.Level) {
	t.Helper()
	if logger == nil {
		t.Fatal("resident serving logger is absent")
	}
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		if logger.Enabled(t.Context(), level) != (level >= minimum) {
			t.Fatalf("retained logger filtering at %s differs from installed minimum %s", level, minimum)
		}
	}
}

func awaitCurrentLogSettings(t *testing.T, ctx context.Context, control graphv1connect.LanternSecurityServiceClient, token string, generation uint64) *pb.GetLogSettingsResponse {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		response, err := control.GetLogSettings(ctx, securityWireRequest(token, &pb.GetLogSettingsRequest{}))
		if err == nil {
			if response.Msg.DesiredGeneration == generation {
				return response.Msg
			}
			if response.Msg.DesiredGeneration > generation {
				t.Fatalf("log policy passed expected generation %d: %d", generation, response.Msg.DesiredGeneration)
			}
		} else if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatal("log settings read failed outside current renewal", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("committed log policy not visible through status-only observation", generation, err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func awaitCurrentOperationalSlowSettings(t *testing.T, ctx context.Context, control graphv1connect.LanternSecurityServiceClient, token string, generation uint64) (*pb.GetOperationalSettingsResponse, *pb.OperationalGroupSettings) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		response, err := control.GetOperationalSettings(ctx, securityWireRequest(token, &pb.GetOperationalSettingsRequest{}))
		if err == nil {
			if response.Msg.SchemaVersion != 1 || len(response.Msg.Groups) != 8 {
				t.Fatal("closed operational status schema", response.Msg)
			}
			for _, state := range response.Msg.Groups {
				if state.Group != pb.OperationalGroup_OPERATIONAL_GROUP_SLOW_RPC {
					continue
				}
				desired := state.GetDesired().GetGeneration()
				if desired == generation {
					return response.Msg, state
				}
				if desired > generation {
					t.Fatal("Slow RPC policy passed expected generation", desired, generation)
				}
			}
		} else if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatal("Slow RPC settings failed outside current renewal", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("Slow RPC committed generation not observed", generation, err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Reuses this gate's existing original fixed cohort and native time owner. It
// adds bounded public happy/refusal/replay assertions, not another campaign.
func exerciseCurrentSlowRPCPolicy(t *testing.T, ctx context.Context, controls []graphv1connect.LanternSecurityServiceClient, runtimes []*provider.SecurityRuntime, owners []*provider.SlowRPCInterceptor, token, reader string) uint64 {
	t.Helper()
	initial, state := awaitCurrentOperationalSlowSettings(t, ctx, controls[0], token, 0)
	if state.Desired != nil || state.AppliedGeneration != 0 || state.Effective.GetSlowRpc().GetThresholdMs() != owners[0].Threshold().Milliseconds() || state.ChangeMode != pb.OperationalSettingsChangeMode_OPERATIONAL_SETTINGS_CHANGE_MODE_HOT {
		t.Fatal("actual Slow RPC bootstrap ownership", state)
	}
	if _, err := controls[0].GetOperationalSettings(ctx, securityWireRequest(reader, &pb.GetOperationalSettingsRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("reader disclosed operational settings", err)
	}
	bad := &pb.OperationalPolicyChange{Version: 1, Values: &pb.OperationalPolicyValues{Group: &pb.OperationalPolicyValues_SlowRpc{SlowRpc: &pb.OperationalSlowRPCValues{ThresholdMs: -1}}}}
	if _, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: initial.Version.CurrentProfile, ExpectedCut: initial.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutOperationalPolicy{PutOperationalPolicy: bad}}}}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatal("negative Slow RPC policy prepared", err)
	}
	unchanged, afterRefusal := awaitCurrentOperationalSlowSettings(t, ctx, controls[0], token, 0)
	if !proto.Equal(unchanged.Version.CurrentCut, initial.Version.CurrentCut) || afterRefusal.Preparation != nil {
		t.Fatal("refusal changed native state")
	}
	for index, threshold := range []int64{1, 0} {
		generation := uint64(index)
		current, _ := awaitCurrentOperationalSlowSettings(t, ctx, controls[0], token, generation)
		change := &pb.OperationalPolicyChange{Version: 1, ExpectedGeneration: generation, Values: &pb.OperationalPolicyValues{Group: &pb.OperationalPolicyValues_SlowRpc{SlowRpc: &pb.OperationalSlowRPCValues{ThresholdMs: threshold}}}}
		review, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: current.Version.CurrentProfile, ExpectedCut: current.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutOperationalPolicy{PutOperationalPolicy: change}}}}}))
		if err != nil || review.Msg.CurrentReview == nil || review.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_ORDINARY {
			t.Fatal("ordinary Slow RPC review", err)
		}
		_, _ = controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: review.Msg.CurrentReview}))
		original := awaitCurrentPublicOriginal(t, ctx, controls[0], token, review.Msg.CurrentReview)
		if original.Disposition != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
			t.Fatal("Slow RPC desired policy did not commit", original)
		}
		replay, err := controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: review.Msg.CurrentReview}))
		if err != nil || !proto.Equal(replay.Msg.GetCurrentResult().GetOriginal(), original) {
			t.Fatal("Slow RPC replay changed original", err)
		}
		for member, control := range controls {
			_, _ = awaitCurrentOperationalSlowSettings(t, ctx, control, token, generation+1)
			awaitCurrentLogOwnerReady(t, ctx, runtimes[member])
			_, state := awaitCurrentOperationalSlowSettings(t, ctx, control, token, generation+1)
			actual := owners[member].Snapshot()
			if state.AppliedGeneration != generation+1 || state.AppliedCut == nil || state.Effective.GetSlowRpc().GetThresholdMs() != threshold || state.Desired.Values.GetSlowRpc().GetThresholdMs() != threshold || state.Application != pb.OperationalSettingsApplicationState_OPERATIONAL_SETTINGS_APPLICATION_STATE_APPLIED || state.Error != pb.OperationalSettingsError_OPERATIONAL_SETTINGS_ERROR_NONE || state.RestartRequired || len(state.Provenance) != 1 || state.Provenance[0].Source != pb.OperationalSettingsSource_OPERATIONAL_SETTINGS_SOURCE_MANAGED || actual.Generation != generation+1 || actual.Threshold.Milliseconds() != threshold {
				t.Fatal("committed Slow RPC did not match actual member owner", member+1, state, actual)
			}
		}
	}
	return 2
}

func awaitCurrentOperationalRateSettings(t *testing.T, ctx context.Context, control graphv1connect.LanternSecurityServiceClient, token string, generation uint64) (*pb.GetOperationalSettingsResponse, *pb.OperationalGroupSettings) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		response, err := control.GetOperationalSettings(ctx, securityWireRequest(token, &pb.GetOperationalSettingsRequest{}))
		if err == nil {
			if response.Msg.SchemaVersion != 1 || len(response.Msg.Groups) != 8 {
				t.Fatal("closed operational status schema", response.Msg)
			}
			for _, state := range response.Msg.Groups {
				if state.Group != pb.OperationalGroup_OPERATIONAL_GROUP_RATE {
					continue
				}
				desired := state.GetDesired().GetGeneration()
				if desired == generation {
					return response.Msg, state
				}
				if desired > generation {
					t.Fatal("Rate policy passed expected generation", desired, generation)
				}
			}
		} else if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatal("Rate settings failed outside current renewal", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("Rate committed generation not observed", generation, err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// This adds two Rate originals to the existing controlled functional cohort.
// Configured-source qualification keeps its existing finite mutation budget.
func exerciseCurrentRatePolicy(t *testing.T, ctx context.Context, controls []graphv1connect.LanternSecurityServiceClient, runtimes []*provider.SecurityRuntime, owners []*provider.RateLimitInterceptor, token string) uint64 {
	t.Helper()
	initial, state := awaitCurrentOperationalRateSettings(t, ctx, controls[0], token, 0)
	actual := owners[0].Snapshot()
	if state.Desired != nil || state.AppliedGeneration != 0 || actual.Error != nil || state.Effective.GetRate().GetRps() != actual.Config.RPS || state.Effective.GetRate().GetBurst() != int64(actual.Config.Burst) || state.ChangeMode != pb.OperationalSettingsChangeMode_OPERATIONAL_SETTINGS_CHANGE_MODE_HOT || len(state.Provenance) != 2 {
		t.Fatal("actual atomic Rate bootstrap ownership", state, actual)
	}
	for _, future := range initial.Groups {
		if future.Group == pb.OperationalGroup_OPERATIONAL_GROUP_SLOW_RPC ||
			future.Group == pb.OperationalGroup_OPERATIONAL_GROUP_RATE ||
			future.Group == pb.OperationalGroup_OPERATIONAL_GROUP_REQUEST ||
			future.Group == pb.OperationalGroup_OPERATIONAL_GROUP_BACKUP ||
			future.Group == pb.OperationalGroup_OPERATIONAL_GROUP_CAPACITY ||
			future.Group == pb.OperationalGroup_OPERATIONAL_GROUP_LIFECYCLE ||
			future.Group == pb.OperationalGroup_OPERATIONAL_GROUP_SEARCH ||
			future.Group == pb.OperationalGroup_OPERATIONAL_GROUP_REPLICATION {
			if future.Application == pb.OperationalSettingsApplicationState_OPERATIONAL_SETTINGS_APPLICATION_STATE_UNAVAILABLE || future.Error == pb.OperationalSettingsError_OPERATIONAL_SETTINGS_ERROR_OWNER_UNAVAILABLE {
				t.Fatal("an actual installed operational group is unavailable", future)
			}
			continue
		}
		if future.Application != pb.OperationalSettingsApplicationState_OPERATIONAL_SETTINGS_APPLICATION_STATE_UNAVAILABLE || future.Error != pb.OperationalSettingsError_OPERATIONAL_SETTINGS_ERROR_OWNER_UNAVAILABLE || future.Effective != nil || future.Desired != nil {
			t.Fatal("uninstalled future owner fabricated availability", future)
		}
	}
	bad := &pb.OperationalPolicyChange{Version: 1, Values: &pb.OperationalPolicyValues{Group: &pb.OperationalPolicyValues_Rate{Rate: &pb.OperationalRateValues{Rps: 1, Burst: 0}}}}
	if _, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: initial.Version.CurrentProfile, ExpectedCut: initial.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutOperationalPolicy{PutOperationalPolicy: bad}}}}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatal("partial Rate pair prepared", err)
	}
	unchanged, refused := awaitCurrentOperationalRateSettings(t, ctx, controls[0], token, 0)
	if !proto.Equal(unchanged.Version.CurrentCut, initial.Version.CurrentCut) || refused.Preparation != nil || owners[0].Snapshot().Generation != 0 {
		t.Fatal("invalid pair changed native or applied state")
	}
	var firstReview *pb.CurrentSecurityReview
	var firstOriginal *pb.CurrentSecurityOriginalOutcome
	for index, pair := range []*pb.OperationalRateValues{{Rps: 1e6, Burst: 1000000}, {Rps: 0, Burst: 0}} {
		generation := uint64(index)
		current, _ := awaitCurrentOperationalRateSettings(t, ctx, controls[0], token, generation)
		change := &pb.OperationalPolicyChange{Version: 1, ExpectedGeneration: generation, Values: &pb.OperationalPolicyValues{Group: &pb.OperationalPolicyValues_Rate{Rate: pair}}}
		prepared, err := controls[0].PrepareSecurityChanges(ctx, securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: current.Version.CurrentProfile, ExpectedCut: current.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutOperationalPolicy{PutOperationalPolicy: change}}}}}))
		if err != nil || prepared.Msg.CurrentReview == nil || prepared.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_ORDINARY {
			t.Fatal("ordinary atomic Rate review", err)
		}
		review := prepared.Msg.CurrentReview
		_, _ = controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: review}))
		original := awaitCurrentPublicOriginal(t, ctx, controls[0], token, review)
		if original.Disposition != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
			t.Fatal("Rate desired policy did not commit", original)
		}
		if index == 0 {
			firstReview, firstOriginal = review, original
		} else if proto.Equal(firstReview.ChangeId, review.ChangeId) || proto.Equal(firstOriginal.ResultingCut, original.ResultingCut) {
			t.Fatal("Rate rollback reused the original instead of a new committed generation")
		}
		replay, err := controls[0].ApplySecurityChanges(ctx, securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: review}))
		if err != nil || !proto.Equal(replay.Msg.GetCurrentResult().GetOriginal(), original) {
			t.Fatal("Rate replay changed the known original", err)
		}
		for member, control := range controls {
			_, _ = awaitCurrentOperationalRateSettings(t, ctx, control, token, generation+1)
			awaitCurrentLogOwnerReady(t, ctx, runtimes[member])
			_, state := awaitCurrentOperationalRateSettings(t, ctx, control, token, generation+1)
			actual := owners[member].Snapshot()
			if state.AppliedGeneration != generation+1 || state.AppliedCut == nil || state.Effective.GetRate().GetRps() != pair.Rps || state.Effective.GetRate().GetBurst() != pair.Burst || !proto.Equal(state.Desired.Values.GetRate(), pair) || state.Application != pb.OperationalSettingsApplicationState_OPERATIONAL_SETTINGS_APPLICATION_STATE_APPLIED || state.Error != pb.OperationalSettingsError_OPERATIONAL_SETTINGS_ERROR_NONE || state.RestartRequired || len(state.Provenance) != 2 || actual.Generation != generation+1 || actual.Config.RPS != pair.Rps || int64(actual.Config.Burst) != pair.Burst || actual.Error != nil {
				t.Fatal("committed Rate pair did not match the actual member owner", member+1, state, actual)
			}
			for _, source := range state.Provenance {
				if source.Source != pb.OperationalSettingsSource_OPERATIONAL_SETTINGS_SOURCE_MANAGED {
					t.Fatal("managed Rate pair lost its source", member+1, state)
				}
			}
		}
	}
	return 2
}

func awaitCurrentLogOwnerReady(t *testing.T, ctx context.Context, runtime *provider.SecurityRuntime) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !runtime.Ready(ctx) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatal("resident log owner did not reconcile the committed generation", ctx.Err())
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func assertCurrentManagedLogSettings(t *testing.T, state *pb.GetLogSettingsResponse, member uint32, desired pb.ManagedLogLevel, desiredGeneration, appliedGeneration uint64, effective pb.ManagedLogLevel) {
	t.Helper()
	source, application := pb.LogSettingsSource_LOG_SETTINGS_SOURCE_ENVIRONMENT, pb.LogSettingsApplicationState_LOG_SETTINGS_APPLICATION_STATE_PENDING
	if appliedGeneration != 0 {
		source = pb.LogSettingsSource_LOG_SETTINGS_SOURCE_MANAGED
	}
	if appliedGeneration == desiredGeneration {
		application = pb.LogSettingsApplicationState_LOG_SETTINGS_APPLICATION_STATE_APPLIED
	}
	if state == nil || state.SchemaVersion != 1 || state.Member != member || state.Desired == nil || state.Desired.Version != 1 || state.Desired.Level != desired || state.DesiredGeneration != desiredGeneration || state.AppliedGeneration != appliedGeneration || state.EffectiveLevel != effective || state.Source != source || state.Adoption != pb.LogPolicyAdoptionState_LOG_POLICY_ADOPTION_STATE_MANAGED || state.Application != application || state.Error != pb.LogSettingsError_LOG_SETTINGS_ERROR_NONE || state.RestartRequired || state.Version == nil || state.Version.CurrentCut == nil {
		t.Fatalf("member %d desired/applied log state differs: %v", member, state)
	}
	if appliedGeneration == 0 {
		if state.AppliedCut != nil {
			t.Fatal("unapplied logger invented an applied cut")
		}
	} else if state.AppliedCut == nil || state.AppliedCut.Sequence == 0 || state.AppliedCut.Sequence > state.Version.CurrentCut.Sequence {
		t.Fatal("applied logger lacks a valid historical installation cut", state.AppliedCut)
	}
}

func awaitCurrentPublicOriginal(t *testing.T, ctx context.Context, control graphv1connect.LanternSecurityServiceClient, token string, review *pb.CurrentSecurityReview) *pb.CurrentSecurityOriginalOutcome {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		response, err := control.GetSecurityChangeStatus(ctx, securityWireRequest(token, &pb.GetSecurityChangeStatusRequest{CurrentProfile: review.Profile, CurrentChangeId: review.ChangeId, CurrentIntentDigest: review.IntentDigest}))
		if err == nil && response.Msg.GetCurrentResult().GetOriginal() != nil {
			return response.Msg.CurrentResult.Original
		}
		if time.Now().After(deadline) {
			t.Fatal("retained original unresolved after status-only recovery", err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Freeze the fixture clock while exercising the public Connect adapters. The
// physical profile must admit the maintained eight-hour phone data without
// disabling the finite expiration clamp used by ordinary fixtures.
func TestCurrentPhysicalFixtureExpirationBounds(t *testing.T) {
	cases := []struct {
		name     string
		physical bool
		ttl      time.Duration
		accepted bool
	}{
		{"ordinary within one hour", false, 30 * time.Minute, true},
		{"ordinary rejects eight hours", false, 8 * time.Hour, false},
		{"physical accepts eight hours", true, 8 * time.Hour, true},
		{"physical rejects twenty-five hours", true, 25 * time.Hour, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				executor := service.NewLanternService(graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)).
					WithTombstoneTTL(currentFixtureTombstoneTTL(tc.physical))
				server := newConnectTestServer(t, executor, nil)
				httpClient := h2cClient()
				t.Cleanup(httpClient.CloseIdleConnections)
				raw := graphv1connect.NewLanternServiceClient(httpClient, server.url)
				ctx := t.Context()
				expiration := time.Now().Add(tc.ttl)
				_, err := raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: "bounded", Value: &pb.Vertex_String_{String_: "value"}, Expiration: timestamppb.New(expiration),
				}}))
				if tc.accepted {
					if err != nil {
						t.Fatalf("PutVertex: %v", err)
					}
					got, err := raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "bounded"}))
					if err != nil || !got.Msg.GetVertex().GetExpiration().AsTime().Equal(expiration) {
						t.Fatalf("GetVertex must preserve exact expiration %v: %v, %v", expiration, got, err)
					}
				} else {
					if connect.CodeOf(err) != connect.CodeInvalidArgument {
						t.Fatalf("PutVertex = %v, want InvalidArgument", err)
					}
					if _, err := raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "bounded"})); connect.CodeOf(err) != connect.CodeNotFound {
						t.Fatalf("rejected vertex must not be stored: %v", err)
					}
				}
				for _, key := range []string{"tail", "head"} {
					if _, err := raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
						Key: key, Value: &pb.Vertex_String_{String_: "endpoint"}, Expiration: timestamppb.New(time.Now().Add(30 * time.Minute)),
					}})); err != nil {
						t.Fatalf("PutVertex endpoint %q: %v", key, err)
					}
				}
				_, err = raw.AddEdge(ctx, connect.NewRequest(&pb.AddEdgeRequest{Edge: &pb.Edge{
					Tail: "tail", Head: "head", Weight: 1, Expiration: timestamppb.New(expiration),
				}}))
				if tc.accepted {
					if err != nil {
						t.Fatalf("AddEdge: %v", err)
					}
					got, err := raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: "tail", Head: "head"}))
					if err != nil || !got.Msg.GetEdge().GetExpiration().AsTime().Equal(expiration) {
						t.Fatalf("GetEdge must preserve exact expiration %v: %v, %v", expiration, got, err)
					}
				} else {
					if connect.CodeOf(err) != connect.CodeInvalidArgument {
						t.Fatalf("AddEdge = %v, want InvalidArgument", err)
					}
					if _, err := raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: "tail", Head: "head"})); connect.CodeOf(err) != connect.CodeNotFound {
						t.Fatalf("rejected edge must not be stored: %v", err)
					}
				}
			})
		})
	}

	t.Run("physical eight-hour receipt write with six-hour retention", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			config := durableReceiptWireConfig(filepath.Join(t.TempDir(), "receipts.wal"), hlc.NodeID{0x55})
			config.Receipt.Retention = 6 * time.Hour
			runtime, err := service.OpenReceiptDatabase(t.Context(), config, true)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = runtime.Close() })
			wire := mountReceiptProtocolWireRuntime(t, runtime, config, provider.NetConfig{}, currentFixtureTombstoneTTL(true), provider.ReceiptModeFresh)
			capability := receiptProtocolCapability(t, wire)
			receiptContext := receiptProtocolContext(t, capability, 0x55, 1, time.UnixMilli(int64(capability.GetServerNowUnixMs())))
			expiration := time.Now().Add(8 * time.Hour)
			put, err := wire.raw.PutVertex(t.Context(), connect.NewRequest(&pb.PutVertexRequest{
				Vertex:         &pb.Vertex{Key: "receipt-eight-hours", Value: &pb.Vertex_String_{String_: "value"}, Expiration: timestamppb.New(expiration)},
				ReceiptContext: receiptContext,
			}))
			if err != nil || put.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("receipt PutVertex = %v, %v", put, err)
			}
			got, err := wire.raw.GetVertex(t.Context(), connect.NewRequest(&pb.GetVertexRequest{Key: "receipt-eight-hours"}))
			if err != nil || !got.Msg.GetVertex().GetExpiration().AsTime().Equal(expiration) {
				t.Fatalf("receipt vertex must preserve exact expiration %v: %v, %v", expiration, got, err)
			}
			status, err := wire.raw.GetReceiptStatus(t.Context(), connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: receiptContext.OperationIds[0]}))
			if err != nil || status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
				status.Msg.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("receipt status must confirm original Put: %v, %v", status, err)
			}
		})
	})
}
