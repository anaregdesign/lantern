package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"
	"github.com/anaregdesign/lantern/core/filewal"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/cmd/commandenv"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type appGuardTestListener struct{}

func (appGuardTestListener) Server() *http.Server   { return &http.Server{} }
func (appGuardTestListener) Listener() net.Listener { return nil }
func (appGuardTestListener) TLSEnabled() bool       { return false }

func TestNewAppRejectsMismatchedGraphWatcherBeforeOtherSetup(t *testing.T) {
	data, err := dataruntime.OpenGraphDatabase(t.Context(), filepath.Join(t.TempDir(), "data"), hlc.NodeID{0x19}, graphcache.NewGraphCache[string, *pb.Vertex](time.Hour), mutationlog.Options{}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	primary := data.Executor()
	owner, err := dataruntime.NewGraphPolicyOwner(data, primary, dataruntime.GraphPolicyConfig{GCInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	lifecycleOwner := service.NewBootstrapLifecyclePolicyOwner(service.LifecyclePolicy{})
	plan, err := service.NewShutdownPlan(lifecycleOwner)
	if err != nil {
		t.Fatal(err)
	}
	// A bare server has no watcher. The constructor must reject it before
	// touching unrelated collaborators (which intentionally remain nil).
	for _, candidate := range []*dataruntime.GraphPolicyOwner{nil, owner, {}} {
		server := (&service.LanternServer{}).WithShutdownPlan(plan)
		app, err := newApp(nil, nil, primary, server, plan, candidate,
			nil, nil, nil, nil, nil, nil, nil, provider.ShutdownConfig{},
			nil, provider.PeerConfig{},
			nil, data, nil, nil, nil, nil, provider.PeerPlaneConfig{},
			provider.DomainMetricsWired{}, provider.CacheGCHooksWired{})
		if err == nil || app != nil {
			t.Fatal("App accepted an absent or foreign graph watcher")
		}
	}
}

func TestNewAppRejectsMismatchedShutdownPlanBeforeOtherSetup(t *testing.T) {
	data, err := dataruntime.OpenGraphDatabase(t.Context(), filepath.Join(t.TempDir(), "data"), hlc.NodeID{0x1a}, graphcache.NewGraphCache[string, *pb.Vertex](time.Hour), mutationlog.Options{}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	primary := data.Executor()
	graphOwner, err := dataruntime.NewGraphPolicyOwner(data, primary, dataruntime.GraphPolicyConfig{GCInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	owner := service.NewBootstrapLifecyclePolicyOwner(service.LifecyclePolicy{})
	plan, err := service.NewShutdownPlan(owner)
	if err != nil {
		t.Fatal(err)
	}
	other, err := service.NewShutdownPlan(owner)
	if err != nil {
		t.Fatal(err)
	}
	server := service.NewLanternServer(appGuardTestListener{}, slog.New(slog.DiscardHandler), service.LifecycleConfig{ShutdownPlan: plan}, nil, graphOwner, nil, nil)
	for _, candidate := range []*service.ShutdownPlan{nil, other} {
		app, err := newApp(nil, nil, primary, server, candidate, graphOwner,
			nil, nil, nil, nil, nil, nil, nil, provider.ShutdownConfig{},
			nil, provider.PeerConfig{},
			nil, data, nil, nil, nil, nil, provider.PeerPlaneConfig{},
			provider.DomainMetricsWired{}, provider.CacheGCHooksWired{})
		if err == nil || app != nil {
			t.Fatal("App accepted an absent or foreign shared shutdown plan")
		}
	}
}

func TestDrainPhaseWithPlanCapturesAfterCancellationBeforeBegin(t *testing.T) {
	owner, err := service.NewLifecyclePolicyOwner(service.LifecyclePolicySnapshot{Generation: 1, Policy: service.LifecyclePolicy{DrainDelay: time.Hour}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := service.NewShutdownPlan(owner)
	if err != nil {
		t.Fatal(err)
	}
	app := (&App{}).WithShutdownPlan(plan)
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		done <- drainPhaseWithPlan(parent, make(chan struct{}), app.shutdownDrainDelay, func() {
			if got := plan.Capture(); got.Generation != 2 {
				t.Errorf("begin saw generation %d", got.Generation)
			}
			if err := owner.Apply(service.LifecyclePolicySnapshot{Generation: 3, Policy: service.LifecyclePolicy{DrainDelay: time.Hour}}); err != nil {
				t.Error(err)
			}
		})
	}()
	if err := owner.Apply(service.LifecyclePolicySnapshot{Generation: 2}); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case drained := <-done:
		if !drained || plan.Capture().Generation != 2 || owner.LifecycleSnapshot().Generation != 3 {
			t.Fatal("shutdown plan changed after first action")
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown used startup or post-begin drain delay")
	}
}

func TestAppRunClosesMutationLogOnCanceledStartup(t *testing.T) {
	runtime, err := dataruntime.OpenGraphDatabase(t.Context(), filepath.Join(t.TempDir(), "data"), hlc.NodeID{1}, graphcache.NewGraphCache[string, *pb.Vertex](time.Hour), mutationlog.Options{}, "")
	if err != nil {
		t.Fatal(err)
	}
	app := &App{runtime: runtime}
	cleanupFailure := errors.New("security abort cleanup failure")
	lifecycle := &appTestSecurityLifecycle{closeErr: cleanupFailure}
	app.security = lifecycle
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := app.Run(ctx); !errors.Is(err, context.Canceled) || !errors.Is(err, cleanupFailure) || lifecycle.closed != 1 || lifecycle.orderly != 0 {
		t.Fatal("startup cancellation hid abort cleanup or declared CLEAN", err)
	}
	if _, err := runtime.GraphStore().Read(); !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("database after failed startup = %v, want closed", err)
	}
}

type appTestSecurityLifecycle struct {
	owned             securityLifecycle
	closed, orderly   int
	closeErr, stopErr error
}

func (s *appTestSecurityLifecycle) Close() error {
	s.closed++
	if s.owned != nil {
		return errors.Join(s.closeErr, s.owned.Close())
	}
	return s.closeErr
}
func (s *appTestSecurityLifecycle) Shutdown() error {
	s.orderly++
	if s.owned != nil {
		return errors.Join(s.stopErr, s.owned.Shutdown())
	}
	return s.stopErr
}

type appTestMetricsWorker struct {
	started chan struct{}
	failure error
	stopped chan struct{}
}

func (w appTestMetricsWorker) Run(ctx context.Context) error {
	close(w.started)
	if w.stopped != nil {
		defer close(w.stopped)
	}
	if w.failure != nil {
		return w.failure
	}
	<-ctx.Done()
	return nil
}

func TestAppRunOnlyCompletedDrainUsesOrderlySecurityShutdown(t *testing.T) {
	for _, phase := range []string{"normal", "shutdown-error", "peer-close-error", "worker-failure", "deadline", "pre-canceled"} {
		t.Run(phase, func(t *testing.T) {
			probe, port := reserveRuntimeTestPort(t)
			if err := probe.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "receipts.wal")
			setDurableRuntimeEnv(t, "fresh", path, port)
			t.Setenv("LANTERN_AUTH_MODE", "off")
			t.Setenv("LANTERN_METRICS_ADDR", "")
			t.Setenv("LANTERN_DRAIN_DELAY_SECONDS", "0")
			app, cleanup, err := initializeApp()
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			lifecycle := &appTestSecurityLifecycle{owned: app.security}
			app.security = lifecycle
			failure := errors.New("injected lifecycle failure")
			worker := appTestMetricsWorker{started: make(chan struct{}), stopped: make(chan struct{})}
			if phase == "worker-failure" {
				worker.failure = failure
			}
			app.metrics = worker
			peerLifecycle := &appTestPeerLifecycle{close: func() error {
				if phase != "pre-canceled" {
					select {
					case <-worker.stopped:
					default:
						t.Error("peer time closed before worker join")
					}
				}
				if lifecycle.closed != 0 || lifecycle.orderly != 0 {
					t.Error("authority closed before peer view")
				}
				if phase == "peer-close-error" {
					return failure
				}
				return nil
			}}
			app.peerIdentity = peerLifecycle
			if phase == "shutdown-error" {
				lifecycle.stopErr = failure
			}
			ctx, cancel := context.WithCancel(t.Context())
			if phase == "deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
			}
			defer cancel()
			if phase == "pre-canceled" {
				cancel()
			}
			done := make(chan error, 1)
			go func() { done <- app.Run(ctx) }()
			if phase != "pre-canceled" {
				<-worker.started
			}
			if phase == "normal" || phase == "shutdown-error" || phase == "peer-close-error" {
				cancel()
			}
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("App did not join")
			}
			if peerLifecycle.closed != 1 {
				t.Fatal("App omitted or repeated peer cleanup", peerLifecycle.closed)
			}
			orderly := phase == "normal" || phase == "shutdown-error"
			if orderly && (lifecycle.orderly != 1 || lifecycle.closed != 0) || !orderly && (lifecycle.orderly != 0 || lifecycle.closed != 1) {
				t.Fatal("wrong terminal lifecycle", lifecycle.orderly, lifecycle.closed)
			}
			switch phase {
			case "normal":
				if err != nil {
					t.Fatal(err)
				}
			case "shutdown-error", "peer-close-error", "worker-failure":
				if !errors.Is(err, failure) {
					t.Fatal("App lost lifecycle error", err)
				}
			case "deadline":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("deadline became success", err)
				}
			case "pre-canceled":
				if !errors.Is(err, context.Canceled) {
					t.Fatal("unstarted app declared normal shutdown", err)
				}
			}
			// Data remains an independent terminal owner, including on sys failure.
			lease, err := filewal.AcquireFileWALLease(path)
			if err != nil {
				t.Fatal("App did not close its data runtime", err)
			}
			_ = lease.Close()
		})
	}
}

var _ provider.MetricsServer = appTestMetricsWorker{}

// TestDrainPhase_SigtermDrainsThenReturns verifies that when the parent
// context is cancelled (SIGTERM), drainPhase invokes begin exactly once and
// then holds for the drain delay before returning — i.e. readiness flips
// before the caller cancels serveCtx, and the listeners stay up for the
// window.
func TestDrainPhase_SigtermDrainsThenReturns(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	serveDone := make(chan struct{}) // never fires
	var begun atomic.Int32

	cancel() // simulate SIGTERM already delivered
	start := time.Now()
	drainPhase(parent, serveDone, 40*time.Millisecond, func() { begun.Add(1) })
	elapsed := time.Since(start)

	if got := begun.Load(); got != 1 {
		t.Fatalf("begin must be called exactly once on drain, got %d", got)
	}
	if elapsed < 40*time.Millisecond {
		t.Fatalf("drainPhase must hold for the drain delay, returned after %s", elapsed)
	}
}

// TestDrainPhase_ServerFailureSkipsDrain verifies that when a server
// goroutine fails first (serveDone fires before SIGTERM), drainPhase returns
// immediately WITHOUT calling begin — a failing server should not be held in
// an artificial drain window.
func TestDrainPhase_ServerFailureSkipsDrain(t *testing.T) {
	parent := context.Background() // never cancelled
	serveDone := make(chan struct{})
	close(serveDone) // a server already failed
	var begun atomic.Int32

	start := time.Now()
	drainPhase(parent, serveDone, time.Hour, func() { begun.Add(1) })
	elapsed := time.Since(start)

	if got := begun.Load(); got != 0 {
		t.Fatalf("begin must NOT be called when a server fails first, got %d", got)
	}
	if elapsed > time.Second {
		t.Fatalf("drainPhase must return promptly on server failure, took %s", elapsed)
	}
}

// TestDrainPhase_ZeroDelayDrainsImmediately verifies that with DrainDelay=0
// drainPhase still flips readiness (calls begin) but returns without waiting.
func TestDrainPhase_ZeroDelayDrainsImmediately(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	serveDone := make(chan struct{})
	var begun atomic.Int32

	start := time.Now()
	drainPhase(parent, serveDone, 0, func() { begun.Add(1) })
	elapsed := time.Since(start)

	if got := begun.Load(); got != 1 {
		t.Fatalf("begin must be called once even with zero delay, got %d", got)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("zero-delay drain must return promptly, took %s", elapsed)
	}
}

// TestDrainPhase_ServerFailureDuringDrainCutsWindow verifies that if a server
// dies *during* the drain window, drainPhase stops waiting early.
func TestDrainPhase_ServerFailureDuringDrainCutsWindow(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	serveDone := make(chan struct{})
	var begun atomic.Int32

	go func() {
		time.Sleep(20 * time.Millisecond)
		close(serveDone)
	}()

	start := time.Now()
	drainPhase(parent, serveDone, time.Hour, func() { begun.Add(1) })
	elapsed := time.Since(start)

	if got := begun.Load(); got != 1 {
		t.Fatalf("begin must be called once, got %d", got)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("drain window must be cut short when a server dies, took %s", elapsed)
	}
}

type appTestPeerLifecycle struct {
	closed int
	close  func() error
}

func (p *appTestPeerLifecycle) Close() error { p.closed++; return p.close() }

func TestStandaloneOFFCLIFreshAndRestart(t *testing.T) {
	build, cancelBuild := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancelBuild()
	binary := filepath.Join(t.TempDir(), "lantern")
	if output, err := exec.CommandContext(build, "go", "build", "-tags=", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build normal Server CLI: %v\n%s", err, output)
	}

	for _, receipt := range []bool{false, true} {
		profile := "graph-only"
		if receipt {
			profile = "receipt"
		}
		t.Run(profile, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "graph")
			node := hlc.NodeID{0x31}
			nodeText := hex.EncodeToString(node[:])
			settings := map[string]string{
				"LANTERN_AUTH_MODE":               "off",
				"LANTERN_NODE_ID":                 nodeText,
				"LANTERN_DATA_DIR":                dir,
				"LANTERN_RECEIPT_MODE":            "graph-only",
				"LANTERN_BACKUP_ENABLED":          "false",
				"LANTERN_BACKUP_RESTORE_ON_START": "false",
				"LANTERN_METRICS_ADDR":            "",
				"LANTERN_DRAIN_DELAY_SECONDS":     "0",
			}
			var epoch mutationreceipt.Epoch
			var policy [32]byte
			if receipt {
				epoch = mutationreceipt.Epoch{0x42}
				store, err := mutationreceipt.New(mutationreceipt.Config{Epoch: epoch, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1048576})
				if err != nil {
					t.Fatal(err)
				}
				policy = store.PolicyFingerprint()
				settings["LANTERN_RECEIPT_MODE"] = "fresh"
				settings["LANTERN_RECEIPT_EPOCH"] = hex.EncodeToString(epoch[:])
				settings["LANTERN_RECEIPT_RETENTION"] = "1h"
				settings["LANTERN_RECEIPT_MAX_ENTRIES"] = "32"
				settings["LANTERN_RECEIPT_MAX_BYTES"] = "1048576"
			}
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			h2 := &http.Client{Transport: &http.Transport{Protocols: protocols}, Timeout: time.Second}
			h1 := &http.Client{Transport: new(http.Transport), Timeout: time.Second}
			t.Cleanup(h2.CloseIdleConnections)
			t.Cleanup(h1.CloseIdleConnections)
			vertex := &pb.Vertex{Key: "standalone:exact", Value: &pb.Vertex_Bytes{Bytes: []byte{0, 17, 255}},
				Expiration: timestamppb.New(time.Now().Add(time.Hour).Truncate(time.Millisecond))}

			origin, _, stop := launchStandaloneOFFCLI(t, binary, settings, 20*time.Second)
			waitStandaloneOFFHealth(t, h2, origin)
			data := graphv1connect.NewLanternServiceClient(h2, origin)
			put, err := data.PutVertex(t.Context(), connect.NewRequest(&pb.PutVertexRequest{Vertex: vertex}))
			if err != nil || put.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("standalone anonymous PutVertex: %v, %v", put, err)
			}
			checkStandaloneOFFWire(t, h1, h2, origin, nodeText, vertex)
			stop()
			first := durableRuntimeCut(t, dir)
			if first.NodeID != node || first.LocalSeq == 0 || first.ReceiptEpoch != epoch || first.ReceiptPolicy != policy ||
				(first.ReceiptGeneration != ([16]byte{})) != receipt || (first.ReceiptHighWaterMillis > 0) != receipt || first.ReceiptCount != 0 {
				t.Fatal("first closed physical cut did not match its standalone durability profile", first)
			}

			if receipt {
				settings["LANTERN_RECEIPT_MODE"] = "restart"
			}
			invalid := maps.Clone(settings)
			invalid["LANTERN_SECURITY_CONFIG_JSON"] = ""
			invalid["LANTERN_PORT"] = "0"
			reject, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			command := exec.CommandContext(reject, binary)
			command.Env = commandenv.ForChild(invalid)
			output, err := command.CombinedOutput()
			if err == nil || reject.Err() != nil || !bytes.Contains(output, []byte("OIDC/security configuration requires explicit LANTERN_AUTH_MODE=oidc")) {
				t.Fatalf("ordinary startup must refuse explicitly present empty security configuration: %v\n%s", err, output)
			}
			if afterRefusal := durableRuntimeCut(t, dir); afterRefusal != first {
				t.Fatal("refused startup changed the committed physical cut", first, afterRefusal)
			}

			origin, _, stop = launchStandaloneOFFCLI(t, binary, settings, 20*time.Second)
			waitStandaloneOFFHealth(t, h2, origin)
			checkStandaloneOFFWire(t, h1, h2, origin, nodeText, vertex)
			stop()
			reopened := durableRuntimeCut(t, dir)
			if reopened.NodeID != first.NodeID || reopened.LocalSeq != first.LocalSeq || reopened.ReceiptEpoch != first.ReceiptEpoch ||
				reopened.ReceiptPolicy != first.ReceiptPolicy || reopened.ReceiptGeneration != first.ReceiptGeneration ||
				reopened.ReceiptHighWaterMillis < first.ReceiptHighWaterMillis || reopened.ReceiptCount != 0 {
				t.Fatal("standalone restart changed the committed Origin or Receipt cut", first, reopened)
			}
		})
	}
}

func launchStandaloneOFFCLI(t *testing.T, binary string, settings map[string]string, lifetime time.Duration) (string, int, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), lifetime)
	t.Cleanup(cancel)
	var nonceBytes [32]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		t.Fatal(err)
	}
	nonce := hex.EncodeToString(nonceBytes[:])
	command := exec.CommandContext(ctx, binary, listenerlaunch.Argument, nonce)
	command.Env = commandenv.ForChild(nil)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	joined := false
	var exit error
	join := func() error {
		if !joined {
			_ = input.Close()
			exit = command.Wait()
			joined = true
			cancel()
		}
		return exit
	}
	t.Cleanup(func() { _ = join() })
	if err := listenerlaunch.Write(input, listenerlaunch.Message{Phase: "reserve", Nonce: nonce}); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReaderSize(output, listenerlaunch.MaxFrame)
	reserved, err := listenerlaunch.Read(reader)
	if err != nil || reserved.Phase != "reserved" || reserved.PID != command.Process.Pid || reserved.Nonce != nonce || reserved.Peer != "" {
		exit := join()
		t.Fatalf("standalone CLI did not reserve exactly the public listener: %v, %v\n%s", err, exit, &stderr)
	}
	_, port, err := net.SplitHostPort(reserved.Public)
	if err != nil {
		t.Fatal(err)
	}
	environment := []string{"LANTERN_PORT=" + port}
	for _, key := range slices.Sorted(maps.Keys(settings)) {
		environment = append(environment, key+"="+settings[key])
	}
	if err := listenerlaunch.Write(input, listenerlaunch.Message{Phase: "configure", Nonce: nonce, Environment: environment}); err != nil {
		t.Fatal(err)
	}
	adopted, err := listenerlaunch.Read(reader)
	if err != nil || adopted.Phase != "adopted" || adopted.PID != reserved.PID || adopted.Nonce != nonce {
		exit := join()
		t.Fatalf("standalone CLI did not adopt the public listener: %v, %v\n%s", err, exit, &stderr)
	}
	return "http://" + net.JoinHostPort("127.0.0.1", port), reserved.PID, func() {
		t.Helper()
		if err := join(); err != nil {
			t.Fatalf("standalone CLI did not stop cleanly: %v\n%s", err, &stderr)
		}
	}
}

func waitStandaloneOFFHealth(t *testing.T, transport *http.Client, origin string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := grpchealth.NewClient(transport, origin)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		response, err := client.Check(ctx, &grpchealth.CheckRequest{})
		if err == nil && response.Status == grpchealth.StatusServing {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("standalone CLI never reported serving: %v, %v", response, err)
		}
	}
}

func checkStandaloneOFFWire(t *testing.T, h1, h2 *http.Client, origin, node string, vertex *pb.Vertex) {
	t.Helper()
	for _, mode := range []struct {
		name string
		http *http.Client
		opts []connect.ClientOption
	}{
		{"h2-connect-proto", h2, nil},
		{"h2-connect-json", h2, []connect.ClientOption{connect.WithProtoJSON()}},
		{"h2-grpc", h2, []connect.ClientOption{connect.WithGRPC()}},
		{"h2-grpc-web", h2, []connect.ClientOption{connect.WithGRPCWeb()}},
		{"http1-connect-json", h1, []connect.ClientOption{connect.WithProtoJSON()}},
	} {
		control := graphv1connect.NewLanternSecurityServiceClient(mode.http, origin, mode.opts...)
		caps, err := control.GetAuthCapabilities(t.Context(), connect.NewRequest(&pb.GetAuthCapabilitiesRequest{}))
		if err != nil || !proto.Equal(caps.Msg, &pb.GetAuthCapabilitiesResponse{Mode: pb.AuthMode_AUTH_MODE_OFF, Ready: true, ProtocolVersion: 1}) {
			t.Fatalf("%s OFF capabilities: %v, %v", mode.name, caps, err)
		}
		data := graphv1connect.NewLanternServiceClient(mode.http, origin, mode.opts...)
		get, err := data.GetVertex(t.Context(), connect.NewRequest(&pb.GetVertexRequest{Key: vertex.GetKey()}))
		if err != nil || !proto.Equal(get.Msg.GetVertex(), vertex) {
			t.Fatalf("%s anonymous GetVertex: %v, %v", mode.name, get, err)
		}
		capability, err := data.GetReceiptCapability(t.Context(), connect.NewRequest(&pb.GetReceiptCapabilityRequest{}))
		if err != nil || !proto.Equal(capability.Msg, &pb.GetReceiptCapabilityResponse{}) {
			t.Fatalf("%s public Receipt capability disclosed a standalone OFF ledger: %v, %v", mode.name, capability, err)
		}
		status, err := data.GetReplicationStatus(t.Context(), connect.NewRequest(&pb.GetReplicationStatusRequest{}))
		if err != nil || status.Msg.GetEnabled() || status.Msg.GetNodeId() != node || len(status.Msg.GetPeers()) != 0 {
			t.Fatalf("%s standalone replication status: %v, %v", mode.name, status, err)
		}
	}
}
