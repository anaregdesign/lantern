package main

import (
	"context"
	"encoding/binary"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var productionReceiptEpoch = mutationreceipt.Epoch{
	0x42, 0x42, 0x42, 0x42, 0x42, 0x42, 0x42, 0x42,
	0x42, 0x42, 0x42, 0x42, 0x42, 0x42, 0x42, 0x42,
}

func productionReceiptEdgeDeleteMutation(
	t *testing.T,
	config mutationreceipt.Config,
	origin hlc.NodeID,
	seq uint64,
	tail, head string,
) *pb.Mutation {
	t.Helper()
	store, err := mutationreceipt.New(config)
	if err != nil {
		t.Fatal(err)
	}
	issued := time.Now().Add(-time.Second)
	id, err := mutationreceipt.NewID(config.Epoch, issued, [24]byte{0x39, byte(seq)})
	if err != nil {
		t.Fatal(err)
	}
	group := mutationreceipt.GroupID{0x4a}
	canonical := []byte{byte(mutationreceipt.DeleteEdge)}
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(tail)))
	canonical = append(canonical, length[:]...)
	canonical = append(canonical, tail...)
	binary.BigEndian.PutUint64(length[:], uint64(len(head)))
	canonical = append(canonical, length[:]...)
	canonical = append(canonical, head...)
	digest := mutationreceipt.IntentDigest(canonical)
	policy := store.PolicyFingerprint()
	stamp := hlc.Timestamp{
		WallNs: time.Now().Add(100 * time.Millisecond).UnixNano(),
		NodeID: origin,
	}
	return &pb.Mutation{
		Seq: seq, Origin: origin[:], NamespaceFormat: "namespaced-v1",
		Hlc: &pb.HLCTimestamp{WallNs: stamp.WallNs, NodeId: origin[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_ReplicatedReceiptEdgeDelete{
			ReplicatedReceiptEdgeDelete: &pb.ReplicatedReceiptEdgeDelete{
				DeploymentEpoch:     config.Epoch[:],
				PolicyFingerprint:   policy[:],
				TombstoneExpiration: timestamppb.New(time.Unix(0, stamp.WallNs).Add(30 * time.Minute)),
				Items: []*pb.ReplicatedReceiptEdgeDeleteItem{{
					Key: &pb.EdgeKey{Tail: "data:" + tail, Head: "data:" + head},
					Receipt: &pb.MutationReceipt{
						OperationId: id.Bytes(), LogicalCallId: group[:],
						ItemIndex: 0, ItemCount: 1, IntentSha256: digest[:],
						DeadlineUnixMs: uint64(issued.Add(config.Retention).UnixMilli()),
						OriginalResult: &pb.ReceiptResult{Result: &pb.ReceiptResult_DeleteEdgeExisted{
							DeleteEdgeExisted: false,
						}},
					},
					CausallyAccepted: false,
				}},
			},
		}},
	}
}

func productionReceiptOperationID(t *testing.T, epoch mutationreceipt.Epoch, seed byte) []byte {
	t.Helper()
	id, err := mutationreceipt.NewID(epoch, time.Now().Add(-time.Second), [24]byte{seed})
	if err != nil {
		t.Fatal(err)
	}
	return id.Bytes()
}

func setDurableRuntimeEnv(t *testing.T, mode, path string, port int) {
	t.Helper()
	t.Setenv("LANTERN_PORT", strconv.Itoa(port))
	t.Setenv("LANTERN_NODE_ID", "31313131313131313131313131313131")
	t.Setenv("LANTERN_RECEIPT_MODE", mode)
	t.Setenv("LANTERN_DATA_DIR", path)
	t.Setenv("LANTERN_RECEIPT_EPOCH", "42424242424242424242424242424242")
	t.Setenv("LANTERN_RECEIPT_RETENTION", "1h")
	t.Setenv("LANTERN_RECEIPT_MAX_ENTRIES", "32")
	t.Setenv("LANTERN_RECEIPT_MAX_BYTES", "1048576")
	t.Setenv("LANTERN_BACKUP_ENABLED", "false")
	t.Setenv("LANTERN_BACKUP_RESTORE_ON_START", "false")
}

func reserveRuntimeTestPort(t *testing.T) (net.Listener, int) {
	t.Helper()
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	return listener, port
}

func TestCompositionRuntimeCertificationPrecedesNetworkConsumers(t *testing.T) {
	source, err := parser.ParseFile(token.NewFileSet(), "composition.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var composition *ast.BlockStmt
	for _, declaration := range source.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok && function.Name.Name == "initializeAppWithListeners" {
			composition = function.Body
			break
		}
	}
	if composition == nil {
		t.Fatal("missing initializeAppWithListeners")
	}

	type invocation struct {
		call   *ast.CallExpr
		assign *ast.AssignStmt
	}
	calls := make(map[string][]invocation)
	callCounts := make(map[string]int)
	ast.Inspect(composition, func(node ast.Node) bool {
		if call, ok := node.(*ast.CallExpr); ok {
			callCounts[types.ExprString(call.Fun)]++
		}
		assignment, ok := node.(*ast.AssignStmt)
		if ok && len(assignment.Rhs) == 1 {
			if call, ok := assignment.Rhs[0].(*ast.CallExpr); ok {
				name := types.ExprString(call.Fun)
				calls[name] = append(calls[name], invocation{call, assignment})
			}
		}
		return true
	})
	oneCall := func(name string) invocation {
		t.Helper()
		if got := callCounts[name]; got != 1 {
			t.Fatalf("composition calls %s %d times, want exactly once", name, got)
		}
		if len(calls[name]) != 1 {
			t.Fatalf("composition does not bind the result of %s", name)
		}
		return calls[name][0]
	}
	ordered := []string{
		"provider.PrepareSecurityRuntime",
		"provider.PrepareDataAuthorStartup",
		"provider.NewServingRuntime",
		"newLanternService",
		"newLanternReplicationService",
		"provider.NewRuntimeCertified",
		"provider.BindSecurityData",
		"provider.NewBackupper",
		"provider.NewWorkloadPeerIdentity",
		"provider.CertifyDataAuthorStartup",
		"provider.NewManagedLogRuntime",
		"provider.NewManagedOperationalRuntime",
		"provider.NewManagedSlowRPCRuntime",
		"provider.NewRateLimitInterceptorProvider",
		"provider.NewRateRecoveryRuntime",
		"provider.NewManagedRateRuntime",
		"provider.NewValidationInterceptorProvider",
		"provider.NewManagedRequestRuntime",
		"provider.NewManagedBackupRuntime",
		"provider.NewGraphPolicyOwner",
		"provider.NewManagedCapacityRuntime",
		"provider.NewServingReadinessGate",
		"provider.NewManagedLifecycleRuntime",
		"provider.NewManagedSearchRuntime",
		"provider.NewWorkloadPeerTransport",
		"provider.NewSnapshotInstallerSelection",
		"provider.NewManagedReplicationRuntime",
		"provider.NewManagedOperationalCertified",
		"provider.NewPublicSecurityCertified",
		"provider.NewOIDCPublicReceiptsCertified",
		"provider.NewListener",
		"provider.NewPublicLanternListener",
		"provider.NewManagedLifecycleConfig",
		"service.NewLanternServer",
		"provider.NewManagedShutdownPlan",
		"provider.NewServingMetricsServer",
		"provider.NewManagedReplicationPump",
		"provider.NewManagedAntiEntropyDriver",
		"provider.NewPeerPlaneServer",
		"newApp",
	}
	previous := token.NoPos
	for _, name := range ordered {
		position := oneCall(name).call.Pos()
		if position <= previous {
			t.Fatalf("composition calls %s out of certification order", name)
		}
		previous = position
	}

	// Check argument identity through the binding returned by each constructor.
	// This keeps the checks independent of local variable names and formatting.
	bindings := []struct {
		consumer string
		start    int
		sources  []string
	}{
		{"provider.PrepareDataAuthorStartup", 1, []string{"provider.NewCacheConfig", "provider.NewPeerPlaneConfig", "provider.NewBackupConfig"}},
		{"provider.BindSecurityData", 1, []string{"provider.PrepareSecurityRuntime", "provider.NewServingRuntime"}},
		{"provider.NewWorkloadPeerIdentity", 1, []string{"provider.NewPeerPlaneConfig", "provider.PrepareSecurityRuntime", "provider.PrepareDataAuthorStartup"}},
		{"newLanternService", 0, []string{"provider.NewServingRuntime"}},
		{"newLanternReplicationService", 0, []string{"provider.NewServingRuntime"}},
		{"provider.NewRuntimeCertified", 0, []string{"provider.NewServingRuntime", "newLanternService", "newLanternReplicationService"}},
		{"provider.CertifyDataAuthorStartup", 1, []string{"provider.NewCacheConfig", "provider.NewWorkloadPeerIdentity"}},
		{"provider.NewManagedRequestRuntime", 1, []string{"provider.NewManagedOperationalRuntime", "newLanternService", "provider.NewValidationInterceptorProvider"}},
		{"provider.NewManagedBackupRuntime", 1, []string{"provider.NewManagedOperationalRuntime", "provider.NewBackupper"}},
		{"provider.NewGraphPolicyOwner", 1, []string{"provider.NewServingRuntime", "newLanternService", "provider.NewRuntimeCertified"}},
		{"provider.NewManagedCapacityRuntime", 1, []string{"provider.NewManagedOperationalRuntime", "provider.NewGraphPolicyOwner"}},
		{"provider.NewManagedLifecycleRuntime", 3, []string{"provider.NewReadinessConfig", "provider.NewServingReadinessGate"}},
		{"provider.NewManagedSearchRuntime", 1, []string{"provider.NewManagedOperationalRuntime", "newLanternService"}},
		{"provider.NewManagedReplicationRuntime", 2, []string{
			"provider.NewPeerConfig", "provider.NewAntiEntropyConfig", "provider.NewWorkloadPeerResolver", "provider.NewReplicationConfig",
			"provider.NewWorkloadPeerTransport", "newLanternService", "provider.NewRuntimeGraph", "provider.NewDomainMetrics", "provider.NewDomainMetrics",
			"provider.NewServingReadinessGate", "provider.NewLogger", "provider.NewSnapshotInstallerSelection", "provider.NewRuntimeCertified", "provider.NewManagedSearchRuntime",
		}},
		{"provider.NewManagedOperationalCertified", 1, []string{
			"provider.PrepareSecurityRuntime", "provider.NewManagedOperationalRuntime", "newLanternService",
			"provider.NewManagedSlowRPCRuntime", "provider.NewManagedRateRuntime", "provider.NewManagedRequestRuntime", "provider.NewManagedBackupRuntime",
			"provider.NewManagedCapacityRuntime", "provider.NewManagedLifecycleRuntime", "provider.NewManagedSearchRuntime", "provider.NewManagedReplicationRuntime",
		}},
		{"provider.NewPublicSecurityCertified", 5, []string{"provider.NewRuntimeCertified", "provider.NewManagedLogRuntime", "provider.NewManagedOperationalCertified"}},
		{"provider.NewOIDCPublicReceiptsCertified", 0, []string{
			"provider.NewReceiptConfig", "provider.PrepareSecurityRuntime", "provider.NewServingRuntime", "newLanternService",
			"provider.NewBackupper", "provider.NewRuntimeCertified", "provider.NewPublicSecurityCertified",
		}},
		{"provider.NewListener", 1, []string{"provider.NewRuntimeCertified", "provider.NewOIDCPublicReceiptsCertified"}},
		{"provider.NewPublicLanternListener", 0, []string{"provider.NewListener"}},
		{"provider.NewManagedLifecycleConfig", 0, []string{"provider.NewManagedLifecycleRuntime"}},
		{"service.NewLanternServer", 0, []string{
			"provider.NewPublicLanternListener", "provider.NewLogger", "provider.NewManagedLifecycleConfig", "provider.NewHealthChecker",
			"provider.NewGraphPolicyOwner", "newLanternService", "newLanternReplicationService",
		}},
		{"provider.NewManagedShutdownPlan", 0, []string{"provider.NewManagedLifecycleRuntime"}},
		{"provider.NewServingMetricsServer", 4, []string{"provider.NewRuntimeCertified", "provider.NewPublicLanternListener"}},
		{"provider.NewManagedReplicationPump", 0, []string{"provider.NewManagedReplicationRuntime"}},
		{"provider.NewManagedAntiEntropyDriver", 0, []string{"provider.NewManagedReplicationRuntime"}},
		{"provider.NewPeerPlaneServer", 1, []string{"provider.NewWorkloadPeerIdentity", "newLanternReplicationService"}},
		{"provider.NewPeerPlaneServer", 5, []string{"provider.NewRuntimeCertified"}},
		{"newApp", 0, []string{
			"provider.NewConfig", "provider.NewLogger", "newLanternService", "service.NewLanternServer", "provider.NewManagedShutdownPlan",
			"provider.NewGraphPolicyOwner", "provider.NewServingMetricsServer",
		}},
		{"newApp", 10, []string{"provider.NewManagedReplicationPump", "provider.NewManagedAntiEntropyDriver", "provider.NewServingReadinessGate", "provider.NewShutdownConfig", "provider.NewBackupper"}},
	}
	for _, binding := range bindings {
		arguments := oneCall(binding.consumer).call.Args
		for offset, source := range binding.sources {
			index := binding.start + offset
			want := types.ExprString(oneCall(source).assign.Lhs[0])
			if index >= len(arguments) {
				t.Fatalf("%s is missing argument %d from %s", binding.consumer, index+1, source)
			}
			if got := types.ExprString(arguments[index]); got != want {
				t.Errorf("%s argument %d = %s, want %s from %s", binding.consumer, index+1, got, want, source)
			}
		}
	}
	prepareArguments := oneCall("provider.PrepareDataAuthorStartup").call.Args
	securityOwner := types.ExprString(oneCall("provider.PrepareSecurityRuntime").assign.Lhs[0])
	if len(prepareArguments) != 5 || types.ExprString(prepareArguments[4]) != securityOwner+".PrepareOIDCPeer" {
		t.Error("D4 selection does not borrow from the security owner used for serving")
	}
	for _, bypass := range []string{
		"provider.NewLifecycleConfig", "provider.NewReplicationPump", "provider.NewAntiEntropyDriver",
		"provider.NewSearchCertifiedReplicationPump", "provider.NewSearchCertifiedAntiEntropyDriver",
		"provider.NewSecurityRuntime",
	} {
		if callCounts[bypass] != 0 {
			t.Errorf("composition bypasses certified owners via %s", bypass)
		}
	}

	owners := []string{"provider.PrepareSecurityRuntime", "provider.PrepareDataAuthorStartup", "provider.NewServingRuntime", "provider.NewWorkloadPeerIdentity", "provider.NewListener", "provider.NewPeerPlaneServer"}
	registrations := calls["append"]
	if len(registrations) != len(owners) {
		t.Fatalf("composition registers %d resource cleanups, want %d", len(registrations), len(owners))
	}
	cleanupStack := types.ExprString(registrations[0].assign.Lhs[0])
	for i, owner := range owners {
		acquisition := oneCall(owner)
		if len(acquisition.assign.Lhs) < 2 {
			t.Fatalf("%s does not return an owned cleanup", owner)
		}
		registration := registrations[i]
		want := types.ExprString(acquisition.assign.Lhs[1])
		arguments := registration.call.Args
		if len(arguments) != 2 || types.ExprString(arguments[0]) != cleanupStack ||
			types.ExprString(registration.assign.Lhs[0]) != cleanupStack || types.ExprString(arguments[1]) != want ||
			registration.call.Pos() <= acquisition.call.Pos() {
			t.Errorf("cleanup for %s is not appended to the shared stack after acquisition", owner)
		}
	}
	reverseCleanup := false
	ast.Inspect(composition, func(node ast.Node) bool {
		loop, ok := node.(*ast.RangeStmt)
		if !ok || loop.Value == nil || types.ExprString(loop.X) != "slices.Backward("+cleanupStack+")" {
			return true
		}
		for _, statement := range loop.Body.List {
			if expression, ok := statement.(*ast.ExprStmt); ok {
				call, ok := expression.X.(*ast.CallExpr)
				if ok && len(call.Args) == 0 && types.ExprString(call.Fun) == types.ExprString(loop.Value) {
					reverseCleanup = true
				}
			}
		}
		return false
	})
	if !reverseCleanup {
		t.Fatal("composition does not release its shared cleanup stack in reverse")
	}
}

func TestInitializeAppDurableBackupProductionUsesCertifiedRuntime(t *testing.T) {
	probe, port := reserveRuntimeTestPort(t)
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	path := filepath.Join(root, "graph")
	backupDir := filepath.Join(root, "backups")
	setDurableRuntimeEnv(t, "fresh", path, port)
	t.Setenv("LANTERN_BACKUP_ENABLED", "true")
	t.Setenv("LANTERN_BACKUP_DIR", backupDir)
	t.Setenv("LANTERN_BACKUP_INSTANCE_ID", "production-receipt")
	t.Setenv("LANTERN_BACKUP_RESTORE_ON_START", "false")

	app, cleanup, err := initializeApp()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if !app.backupper.UsesExecutor(app.svc) {
		t.Fatal("App backup producer differs from the certified primary")
	}
	if !app.graphPolicy.OwnsInstallation(app.runtime, app.svc) || !app.server.UsesWatcher(app.graphPolicy) {
		t.Fatal("App GC watcher differs from the certified graph owner")
	}
	fingerprint := app.svc.SearchConfigFingerprint()
	if !app.security.(*provider.SecurityRuntime).UsesManagedReplicationWorkers(app.svc, app.pump, app.antiEntropy) || fingerprint == "" || app.pump.SearchConfigFingerprint() != fingerprint || app.antiEntropy.SearchConfigFingerprint() != fingerprint || !app.antiEntropy.UsesPump(app.pump) {
		t.Fatal("App peer workers did not capture the final installed Search fingerprint together")
	}
	foreignPump := replication.NewPump(replication.Config{SearchConfigFingerprint: fingerprint}, nil, nil)
	foreignAnti := replication.NewAntiEntropy(replication.AntiEntropyConfig{Pump: foreignPump, SearchConfigFingerprint: fingerprint}, nil, nil, nil)
	if candidate, err := newApp(nil, nil, app.svc, app.server, app.shutdownPlan, app.graphPolicy,
		nil, nil, nil, nil, foreignPump, foreignAnti, nil, provider.ShutdownConfig{},
		nil, provider.PeerConfig{},
		nil, app.runtime, nil, nil, app.security.(*provider.SecurityRuntime), nil, provider.PeerPlaneConfig{},
		provider.DomainMetricsWired{}, provider.CacheGCHooksWired{}); err == nil || candidate != nil {
		t.Fatal("App accepted equal-fingerprint foreign workers before other setup")
	}

	if !app.server.UsesShutdownPlan(app.shutdownPlan) || app.shutdownPlan.Current().Generation != 0 {
		t.Fatal("App and public HTTP server do not share the bootstrap shutdown plan")
	}
	stats, err := app.backupper.BackupNow(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Members != 2 || stats.Bytes <= 0 {
		t.Fatalf("production receipt backup stats = %+v", stats)
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !entries[0].IsDir() || !strings.HasPrefix(entries[0].Name(), "lantern-tarp-") {
		t.Fatalf("private recovery points = %v", entries)
	}
	point := filepath.Join(backupDir, entries[0].Name())
	info, err := tarp.VerifyBackup(t.Context(), filepath.Join(point, "image"))
	if err != nil || info.LastUserSequence == 0 {
		t.Fatalf("native backup %v, %v", info, err)
	}
	if _, err = os.Stat(filepath.Join(point, "cut.json")); err != nil {
		t.Fatal(err)
	}
	capability, err := app.svc.GetReceiptCapability(t.Context(), &pb.GetReceiptCapabilityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if capability.GetEnabled() {
		t.Fatal("durable backup production enabled public receipt capability")
	}
	if _, err := app.svc.GetReceiptStatus(
		t.Context(),
		&pb.GetReceiptStatusRequest{
			OperationId: productionReceiptOperationID(t, productionReceiptEpoch, 0x81),
		},
	); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("durable backup production receipt status = %v, want FailedPrecondition", err)
	}
}

func TestInitializeAppDurableProductionWritesRestart(t *testing.T) {
	probe, port := reserveRuntimeTestPort(t)
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "graph")
	setDurableRuntimeEnv(t, "fresh", path, port)
	t.Setenv("LANTERN_MAX_VERTEX_CAUSAL_ENTRIES", "2")

	app, cleanup, err := initializeApp()
	if err != nil {
		t.Fatal(err)
	}
	if app == nil || cleanup == nil || !app.runtime.ReceiptsEnabled() {
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("fresh durable app = %p, cleanup %v", app, cleanup != nil)
	}
	ctx := context.Background()
	future := timestamppb.New(time.Now().Add(time.Hour))
	for _, key := range []string{"local-live", "local-remove"} {
		response, err := app.svc.PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: "data:" + key, Expiration: future},
		})
		if err != nil {
			cleanup()
			t.Fatalf("local Put %q: %v", key, err)
		}
		if response.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			cleanup()
			t.Fatalf("local Put %q outcome = %v", key, response.GetOutcome())
		}
	}
	if response, err := app.svc.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "data:local-remove"}); err != nil {
		cleanup()
		t.Fatalf("local Delete: %v", err)
	} else if !response.GetExisted() {
		cleanup()
		t.Fatal("local Delete did not remove the existing vertex")
	}
	receiptTail, receiptHead := "receipt-tail", "receipt-head"
	if response, err := app.svc.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{
		Tail: "data:" + receiptTail, Head: "data:" + receiptHead, Weight: 1, Expiration: future,
	}}); err != nil || response.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		cleanup()
		t.Fatalf("local receipt fixture PutEdge = (%v, %v)", response, err)
	}

	remote := hlc.NodeID{0x72}
	base := time.Now()
	remoteOps := []*pb.MutationOp{
		{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{
				Key:        "data:remote-barrier",
				Expiration: timestamppb.New(base.Add(-time.Minute)),
			},
		}}},
		{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: "data:remote-live", Expiration: future},
		}}},
		{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{
			Key: "data:remote-absent",
		}}},
	}
	for i, op := range remoteOps {
		seq := uint64(i + 1)
		mutation := &pb.Mutation{
			NamespaceFormat: "namespaced-v1",
			Origin:          remote[:],
			Seq:             seq,
			Hlc: &pb.HLCTimestamp{
				NodeId: remote[:],
				WallNs: base.Add(time.Duration(i) * time.Nanosecond).UnixNano(),
			},
			Op: op,
		}
		if _, ok := op.GetOp().(*pb.MutationOp_DeleteVertex); ok {
			mutation.TombstoneExpiration = timestamppb.New(base.Add(time.Hour))
		}
		if err := app.svc.ApplyMutation(ctx, mutation); err != nil {
			cleanup()
			t.Fatalf("remote mutation %d: %v", seq, err)
		}
	}
	receiptConfig := mutationreceipt.Config{
		Epoch: app.cfg.Receipts.Epoch, Retention: app.cfg.Receipts.Retention,
		MaxEntries: app.cfg.Receipts.MaxEntries, MaxBytes: uint64(app.cfg.Receipts.MaxBytes),
	}
	receiptMutation := productionReceiptEdgeDeleteMutation(
		t, receiptConfig, remote, 4, receiptTail, receiptHead,
	)
	if err := app.svc.ApplyMutation(ctx, receiptMutation); err != nil {
		cleanup()
		t.Fatalf("production durable receipt follower apply: %v", err)
	}
	if response, err := app.svc.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "data:" + receiptTail, Head: "data:" + receiptHead}); response != nil ||
		connect.CodeOf(err) != connect.CodeNotFound {
		cleanup()
		t.Fatalf("receipt follower graph decision = %v, %v, want absent", response, err)
	}
	if stats := app.runtime.GraphCache().CausalMetadataStats(); stats.VertexEntries != 5 ||
		!stats.VertexOverLimit || stats.VertexRejected != 0 {
		cleanup()
		t.Fatalf("fresh causal metadata = %+v, want five accepted over a limit of two", stats)
	}
	if length, capacity, evicted := app.runtime.MutationLogStats(); length != 8 ||
		capacity < length || evicted != 0 {
		cleanup()
		t.Fatalf("fresh mutation Log = len %d cap %d evicted %d, want 8, >=8, 0", length, capacity, evicted)
	}
	if got := app.svc.LocalSeq(app.cfg.Replication.NodeID); got != 4 {
		cleanup()
		t.Fatalf("fresh local origin sequence = %d, want 4", got)
	}
	if got, err := app.svc.CommittedOriginSequence(ctx, remote); err != nil || got != 4 {
		cleanup()
		t.Fatalf("fresh remote origin sequence = %d/%v, want 4", got, err)
	}
	cleanup()

	firstCut := durableRuntimeCut(t, path)
	firstHighWater := firstCut.ReceiptHighWaterMillis
	if firstCut.ReceiptGeneration == ([16]byte{}) || firstCut.ReceiptEpoch != productionReceiptEpoch {
		t.Fatalf("missing persisted receipt identity: %+v", firstCut)
	}
	if firstHighWater <= 0 {
		t.Fatalf("fresh persisted receipt clock high-water = %d, want positive", firstHighWater)
	}
	setDurableRuntimeEnv(t, "restart", path, port)
	t.Setenv("LANTERN_MAX_VERTEX_CAUSAL_ENTRIES", "2")
	restarted, cleanupRestart, err := initializeApp()
	if err != nil {
		t.Fatal(err)
	}
	if restarted == nil || cleanupRestart == nil || !restarted.runtime.ReceiptsEnabled() {
		if cleanupRestart != nil {
			cleanupRestart()
		}
		t.Fatalf("restarted durable app = %p, cleanup %v", restarted, cleanupRestart != nil)
	}
	if length, capacity, evicted := restarted.runtime.MutationLogStats(); length != 8 ||
		capacity < length || evicted != 0 {
		cleanupRestart()
		t.Fatalf("restarted mutation Log = len %d cap %d evicted %d, want 8, >=8, 0", length, capacity, evicted)
	}
	if got := restarted.svc.LocalSeq(restarted.cfg.Replication.NodeID); got != 4 {
		cleanupRestart()
		t.Fatalf("restarted local origin sequence = %d, want 4", got)
	}
	if got, err := restarted.svc.CommittedOriginSequence(ctx, remote); err != nil || got != 4 {
		cleanupRestart()
		t.Fatalf("restarted remote origin sequence = %d/%v, want 4", got, err)
	}
	for _, key := range []string{"local-live", "remote-live"} {
		response, err := restarted.svc.GetVertex(ctx, &pb.GetVertexRequest{Key: "data:" + key})
		if err != nil || response.GetVertex().GetKey() != "data:"+key {
			cleanupRestart()
			t.Fatalf("restarted live vertex %q = %v, %v", key, response.GetVertex(), err)
		}
	}
	for _, key := range []string{"local-remove", "remote-barrier", "remote-absent"} {
		if response, err := restarted.svc.GetVertex(ctx, &pb.GetVertexRequest{Key: "data:" + key}); response != nil ||
			connect.CodeOf(err) != connect.CodeNotFound {
			cleanupRestart()
			t.Fatalf("restarted absent vertex %q = %v, %v", key, response, err)
		}
	}
	const remotePrefix = "remote-"
	public := restarted.svc.Public()
	if count, err := public.CountVerticesByPrefix(ctx, &pb.CountVerticesByPrefixRequest{Prefix: remotePrefix}); err != nil || count.GetCount() != 1 {
		cleanupRestart()
		t.Fatalf("restarted public prefix count = %v, %v, want 1", count, err)
	}
	if page, err := public.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: remotePrefix, Limit: 2}); err != nil ||
		len(page.GetKeys()) != 1 || page.GetKeys()[0] != "remote-live" || len(page.GetNextCursor()) != 0 {
		cleanupRestart()
		t.Fatalf("restarted public prefix keys = %v, %v, want only remote-live with no cursor", page, err)
	}
	if response, err := restarted.svc.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "data:" + receiptTail, Head: "data:" + receiptHead}); response != nil ||
		connect.CodeOf(err) != connect.CodeNotFound {
		cleanupRestart()
		t.Fatalf("restarted receipt follower graph decision = %v, %v, want absent", response, err)
	}
	if err := restarted.svc.ApplyMutation(ctx, receiptMutation); err != nil {
		cleanupRestart()
		t.Fatalf("restarted receipt follower duplicate: %v", err)
	}
	if length, _, _ := restarted.runtime.MutationLogStats(); length != 8 {
		cleanupRestart()
		t.Fatalf("receipt follower duplicate changed mutation Log length to %d", length)
	}
	if stats := restarted.runtime.GraphCache().CausalMetadataStats(); stats.VertexEntries != 5 ||
		!stats.VertexOverLimit || stats.VertexRejected != 0 {
		cleanupRestart()
		t.Fatalf("restarted causal metadata = %+v, want five certified effects over a limit of two", stats)
	}
	capability, err := restarted.svc.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil {
		cleanupRestart()
		t.Fatal(err)
	}
	if capability.GetEnabled() {
		cleanupRestart()
		t.Fatal("durable restart enabled public receipt capability")
	}
	if _, err := restarted.svc.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{
		OperationId: productionReceiptOperationID(t, productionReceiptEpoch, 0x82),
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		cleanupRestart()
		t.Fatalf("durable restart receipt status error = %v, want failed precondition", err)
	}
	cleanupRestart()

	secondCut := durableRuntimeCut(t, path)
	if secondCut.ReceiptGeneration != firstCut.ReceiptGeneration || secondCut.ReceiptEpoch != firstCut.ReceiptEpoch || secondCut.ReceiptDigest != firstCut.ReceiptDigest || secondCut.ReceiptCount != firstCut.ReceiptCount || secondCut.LocalSeq != firstCut.LocalSeq || secondCut.Digest != firstCut.Digest {
		t.Fatalf("persisted receipt or relay binding changed across restart: %+v vs %+v", firstCut, secondCut)
	}
	secondHighWater := secondCut.ReceiptHighWaterMillis
	if secondHighWater < firstHighWater {
		t.Fatalf("receipt clock high-water moved backward across restart: %d < %d", secondHighWater, firstHighWater)
	}
}

func TestInitializeAppDurableFailureClosesPartialOwners(t *testing.T) {
	blocker, port := reserveRuntimeTestPort(t)
	defer func() {
		if err := blocker.Close(); err != nil {
			t.Error(err)
		}
	}()
	path := filepath.Join(t.TempDir(), "graph")
	setDurableRuntimeEnv(t, "fresh", path, port)

	app, cleanup, err := initializeApp()
	if app != nil || cleanup != nil || !errors.Is(err, syscall.EADDRINUSE) {
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("initializeApp with occupied listener = %p, %v, %v", app, cleanup != nil, err)
	}
	lease, err := graphstore.OpenExisting(t.Context(), path, hlc.NodeID{})
	if err != nil {
		t.Fatalf("listener construction failure leaked durable lease: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	launch, err := listenerlaunch.Reserve(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer launch.Close()
	public, _ := launch.Addresses()
	address, err := net.ResolveTCPAddr("tcp", public)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("LANTERN_RECEIPT_MODE", "restart")
	t.Setenv("LANTERN_PORT", strconv.Itoa(address.Port))
	// Keep both reservations held: restart must adopt its existing socket,
	// rather than close a probe and race to bind the same port again.
	func() {
		app, cleanup, err := initializeAppWithListeners(t.Context(), launch)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			t.Fatalf("restart after partial owner cleanup: %v", err)
		}
		if app == nil || cleanup == nil || !app.runtime.ReceiptsEnabled() {
			t.Fatalf("restart app = %p, cleanup %v", app, cleanup != nil)
		}
		if err := launch.Adopted(); err != nil {
			t.Fatalf("restart did not adopt its reserved listener: %v", err)
		}
		for _, held := range []string{blocker.Addr().String(), public} {
			competitor, err := net.Listen("tcp", held)
			if competitor != nil {
				_ = competitor.Close()
			}
			if !errors.Is(err, syscall.EADDRINUSE) {
				t.Fatalf("owned listener %s is not held: %v", held, err)
			}
		}
	}()
	lease, err = graphstore.OpenExisting(t.Context(), path, hlc.NodeID{})
	if err != nil {
		t.Fatalf("composition cleanup leaked durable lease: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInitializeAppFailureAfterPublicListenerAdoptionReleasesOwners(t *testing.T) {
	launch, err := listenerlaunch.Reserve(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer launch.Close()
	public, _ := launch.Addresses()
	address, err := net.ResolveTCPAddr("tcp", public)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "graph")
	setDurableRuntimeEnv(t, "fresh", path, address.Port)
	// The LLM constructor runs after certified listener adoption and rejects
	// the missing model locally before creating a client.
	t.Setenv("LANTERN_LLM_PROVIDER", "openai")
	t.Setenv("LANTERN_LLM_MODEL", "")

	app, cleanup, err := initializeAppWithListeners(t.Context(), launch)
	if app != nil || cleanup != nil || err == nil || !strings.Contains(err.Error(), "LANTERN_LLM_MODEL is required") {
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("initializeAppWithListeners after adoption = %p, %v, %v", app, cleanup != nil, err)
	}
	if err := launch.Adopted(); err != nil {
		t.Fatalf("composition did not reach certified public listener adoption: %v", err)
	}
	// Rebind while the launch owner is still live so it cannot mask a missing
	// composition rollback.
	listener, err := net.Listen("tcp", public)
	if err != nil {
		t.Fatalf("late composition failure leaked public listener: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	lease, err := graphstore.OpenExisting(t.Context(), path, hlc.NodeID{})
	if err != nil {
		t.Fatalf("late composition failure leaked durable lease: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInitializeAppRejectsUncertifiedRestartBeforeListener(t *testing.T) {
	probe, port := reserveRuntimeTestPort(t)
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "missing-graph")
	setDurableRuntimeEnv(t, "restart", path, port)

	app, cleanup, err := initializeApp()
	if app != nil || cleanup != nil || !errors.Is(err, os.ErrNotExist) {
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("uncertified restart = %p, %v, %v", app, cleanup != nil, err)
	}
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		t.Fatalf("uncertified restart reached listener construction: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInitializeAppRejectsImplicitDurableNodeIDBeforeFilesOrListener(t *testing.T) {
	probe, port := reserveRuntimeTestPort(t)
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "graph")
	setDurableRuntimeEnv(t, "fresh", path, port)
	t.Setenv("LANTERN_NODE_ID", "")

	app, cleanup, err := initializeApp()
	if app != nil || cleanup != nil || err == nil || !strings.Contains(err.Error(), "LANTERN_NODE_ID") {
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("implicit durable node ID = %p, %v, %v", app, cleanup != nil, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("implicit durable node ID created a graph database: %v", err)
	}
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		t.Fatalf("implicit durable node ID reached listener construction: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInitializeAppGraphOnlyDefault(t *testing.T) {
	probe, port := reserveRuntimeTestPort(t)
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LANTERN_PORT", strconv.Itoa(port))
	t.Setenv("LANTERN_NODE_ID", "31313131313131313131313131313131")
	t.Setenv("LANTERN_RECEIPT_MODE", "graph-only")
	t.Setenv("LANTERN_DATA_DIR", filepath.Join(t.TempDir(), "graph"))
	t.Setenv("LANTERN_RECEIPT_EPOCH", "")
	t.Setenv("LANTERN_RECEIPT_RETENTION", "0s")
	t.Setenv("LANTERN_RECEIPT_MAX_ENTRIES", "0")
	t.Setenv("LANTERN_RECEIPT_MAX_BYTES", "0")
	t.Setenv("LANTERN_BACKUP_ENABLED", "false")
	t.Setenv("LANTERN_BACKUP_RESTORE_ON_START", "false")

	app, cleanup, err := initializeApp()
	if err != nil {
		t.Fatal(err)
	}
	if cleanup == nil || app == nil || app.runtime.ReceiptsEnabled() ||
		app.cfg.Receipts.Mode != "graph-only" {
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("graph-only app = %p, cleanup %v, mode %q", app, cleanup != nil, app.cfg.Receipts.Mode)
	}
	if !app.graphPolicy.OwnsInstallation(app.runtime, app.svc) || !app.server.UsesWatcher(app.graphPolicy) {
		cleanup()
		t.Fatal("graph-only App does not share its exact installed graph owner")
	}
	graphOnlyReceipt := productionReceiptEdgeDeleteMutation(t, mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x42}, Retention: time.Hour,
		MaxEntries: 32, MaxBytes: 1 << 20,
	}, hlc.NodeID{0x72}, 1, "graph-only-tail", "graph-only-head")
	if err := app.svc.ApplyMutation(context.Background(), graphOnlyReceipt); connect.CodeOf(err) != connect.CodeUnimplemented {
		cleanup()
		t.Fatalf("graph-only receipt follower apply = %v, want Unimplemented", err)
	}
	if got, err := app.svc.CommittedOriginSequence(t.Context(), hlc.NodeID{0x72}); err != nil || got != 0 {
		cleanup()
		t.Fatalf("graph-only receipt rejection left origin at %d/%v, want absent", got, err)
	}
	if length, _, _ := app.runtime.MutationLogStats(); length != 0 {
		cleanup()
		t.Fatalf("graph-only receipt rejection changed mutation Log length to %d", length)
	}
	cleanup()
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		t.Fatalf("graph-only composition cleanup leaked listener: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
}
