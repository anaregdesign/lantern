package provider

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/internal/operationalpolicy"
	"github.com/anaregdesign/lantern/server/internal/security"
	"google.golang.org/protobuf/proto"
)

// searchPeerTestFixture is shared by the paired Pump and anti-entropy provider
// tests. It constructs real data resources without starting peer workers.
type searchPeerTestFixture struct {
	manager     *ManagedOperationalRuntime
	primary     *dataruntime.Executor
	cache       *graphcache.GraphCache[string, *pb.Vertex]
	certified   runtimeCertified
	search      managedSearchCertified
	installer   *SnapshotInstallerSelection
	bootstrapFP string
	recoveredFP string
}

func newSearchPeerTestFixture(t *testing.T, recovered bool) searchPeerTestFixture {
	t.Helper()
	data, primary := managedSearchTestPrimary(t)
	peer := data.Replication()
	certified, err := NewRuntimeCertified(data, primary, peer, NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	f := searchPeerTestFixture{primary: primary, cache: data.GraphCache(), certified: certified, bootstrapFP: primary.SearchConfigFingerprint()}
	f.installer, err = NewSnapshotInstallerSelection(ReceiptConfig{Mode: ReceiptModeGraphOnly}, GraphSnapshotSpoolConfig{}, PeerPlaneConfig{},
		CacheConfig{}, SearchConfig{}, data, primary, nil, certified)
	if err != nil {
		t.Fatal(err)
	}
	if recovered {
		policy := managedSearchTestPolicy(t, primary, 7)
		projection := operationalRuntimeTestPrepare(operationalRuntimeTestProjection(3), operationalpolicy.GroupSearch)
		if err := projection.Policies.Set(operationalpolicy.GroupSearch, policy); err != nil {
			t.Fatal(err)
		}
		f.manager, _ = operationalRuntimeTestManager(t, projection)
		f.manager.bootstrap = managedSearchBootstrap()
		f.manager.runtime.data = data
		f.manager.runtime.managedOperational = f.manager
		f.recoveredFP = policy.CompatibilityFingerprint
	} else {
		f.manager, err = NewManagedOperationalRuntime(t.Context(), &SecurityRuntime{mode: "off", data: data}, managedSearchBootstrap())
		if err != nil {
			t.Fatal(err)
		}
	}
	f.search, err = NewManagedSearchRuntime(t.Context(), f.manager, primary)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f searchPeerTestFixture) pump(t *testing.T) searchPumpCertified {
	t.Helper()
	result, err := NewSearchCertifiedReplicationPump(PeerConfig{}, nil, ReplicationConfig{}, nil, f.primary, f.cache, nil, nil, nil, f.installer, f.certified, f.manager, f.search)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSearchCertifiedPumpUsesRecoveredFingerprintAndKeepsPendingInstallation(t *testing.T) {
	f := newSearchPeerTestFixture(t, true)
	if f.recoveredFP == "" || f.recoveredFP == f.bootstrapFP || f.primary.SearchConfigFingerprint() != f.recoveredFP {
		t.Fatal("fixture did not restore a distinct Search fingerprint")
	}
	witness := f.pump(t)
	pump, err := NewSearchReplicationPump(witness)
	if err != nil || pump != witness.pump || pump.SearchConfigFingerprint() != f.recoveredFP {
		t.Fatal("Pump captured pre-restoration Search policy", err)
	}
	next := managedSearchTestPolicy(t, f.primary, 8)
	next.Values.Search.MaxQueryBytes--
	next.CompatibilityFingerprint, err = f.search.runtime.PreviewOperationalPolicy(next.Values)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.search.runtime.ApplyOperationalPolicy(*next); err != nil {
		t.Fatal(err)
	}
	selected, err := NewSearchReplicationPump(witness)
	if err != nil || selected != pump || !f.search.runtime.owner.Status().PendingRestart ||
		pump.SearchConfigFingerprint() != f.recoveredFP || f.primary.SearchConfigFingerprint() != f.recoveredFP {
		t.Fatal("desired Search change replaced an installed worker", err)
	}
	if err := f.search.runtime.owner.Restart(f.search.runtime.owner.Status().Desired); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSearchReplicationPump(witness); err == nil {
		t.Fatal("stale Search installation retained its worker selector")
	}
	if _, err := NewSearchCertifiedReplicationPump(PeerConfig{}, nil, ReplicationConfig{}, nil, f.primary, f.cache, nil, nil, nil, f.installer, f.certified, f.manager, f.search); err == nil {
		t.Fatal("stale Search installation constructed another worker")
	}
}

func TestSearchCertifiedPumpRefusesForeignComposition(t *testing.T) {
	f := newSearchPeerTestFixture(t, false)
	foreign := newSearchPeerTestFixture(t, false)
	if foreign.primary.SearchConfigFingerprint() != f.primary.SearchConfigFingerprint() {
		t.Fatal("fixture must exercise equal-valued foreign resources")
	}
	for name, mutate := range map[string]func(*searchPeerTestFixture){
		"missing Snapshot installer":  func(f *searchPeerTestFixture) { f.installer = nil },
		"missing installer":           func(f *searchPeerTestFixture) { f.installer = nil },
		"missing manager":             func(f *searchPeerTestFixture) { f.manager = nil },
		"foreign manager":             func(f *searchPeerTestFixture) { f.manager = foreign.manager },
		"missing primary":             func(f *searchPeerTestFixture) { f.primary = nil },
		"foreign primary":             func(f *searchPeerTestFixture) { f.primary = foreign.primary },
		"missing graph":               func(f *searchPeerTestFixture) { f.cache = nil },
		"foreign graph":               func(f *searchPeerTestFixture) { f.cache = foreign.cache },
		"invalid runtime certificate": func(f *searchPeerTestFixture) { f.certified.valid = false },
		"foreign runtime certificate": func(f *searchPeerTestFixture) { f.certified = foreign.certified },
		"missing Search":              func(f *searchPeerTestFixture) { f.search = managedSearchCertified{} },
		"foreign Search":              func(f *searchPeerTestFixture) { f.search = foreign.search },
	} {
		t.Run(name, func(t *testing.T) {
			wrong := f
			mutate(&wrong)
			if _, err := NewSearchCertifiedReplicationPump(PeerConfig{}, nil, ReplicationConfig{}, nil, wrong.primary, wrong.cache, nil, nil, nil, wrong.installer, wrong.certified, wrong.manager, wrong.search); err == nil {
				t.Fatal("foreign Search worker composition accepted")
			}
		})
	}
	if _, err := NewSearchReplicationPump(searchPumpCertified{}); err == nil {
		t.Fatal("empty Pump witness accepted")
	}
	witness := f.pump(t)
	witness.fingerprint = foreign.primary.SearchConfigFingerprint() + "changed"
	if _, err := NewSearchReplicationPump(witness); err == nil {
		t.Fatal("fingerprint contradiction accepted")
	}
}

// The default provider Pump must use signed capability discovery, the scoped
// H2 client and the reopened executor's committed frontier together.
func TestDefaultProviderPumpUsesCountedNativeResumeAfterDurableReopen(t *testing.T) {
	t.Run("GraphOnly", func(t *testing.T) { testDefaultProviderCountedReconnect(t, false) })
	t.Run("Receipt", func(t *testing.T) { testDefaultProviderCountedReconnect(t, true) })
}

func testDefaultProviderCountedReconnect(t *testing.T, receipts bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	launch, address, peers := countedPumpTestPeers(t, ctx)
	limits := NetConfig{MaxRecvMsgBytes: 1 << 20, MaxSendMsgBytes: 1 << 20}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	donorID, receiverID, thirdID := hlc.NodeID{1}, hlc.NodeID{2}, hlc.NodeID{3}
	donorDir, receiverDir := filepath.Join(t.TempDir(), "donor"), filepath.Join(t.TempDir(), "receiver")
	donor := openCountedPumpTestNode(t, donorDir, donorID, receipts, true, limits)
	receiver := openCountedPumpTestNode(t, receiverDir, receiverID, receipts, true, limits)
	plane, closePlane, err := NewPeerPlaneServer(PeerPlaneConfig{ListenAddress: address}, peers[0],
		donor.data.Replication(), limits, logger, donor.certified, launch)
	if err != nil {
		t.Fatal(err)
	}
	var counted, plain, snapshot, wrongProtocol atomic.Int32
	next := plane.server.Handler
	plane.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure:
			counted.Add(1)
			if r.ProtoMajor != 2 {
				wrongProtocol.Add(1)
			}
		case graphv1connect.LanternReplicationServiceSubscribeProcedure:
			plain.Add(1)
		case graphv1connect.LanternReplicationServiceSnapshotProcedure:
			snapshot.Add(1)
		}
		next.ServeHTTP(w, r)
	})
	planeStopped := make(chan error, 1)
	go func() { planeStopped <- plane.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		defer closePlane()
		if err := <-planeStopped; err != nil {
			t.Error(err)
		}
	})
	donorURL := "https://" + address
	put := func(key string, receipt *pb.MutationReceiptContext) {
		t.Helper()
		result, err := donor.primary.Public().PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}}, ReceiptContext: receipt,
		})
		if err != nil || result.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("donor Put %s = %v, %v", key, result, err)
		}
	}
	put("donor-first", nil)
	if err := donor.primary.ApplyMutation(ctx, &pb.Mutation{
		NamespaceFormat: keyspace.Version, Origin: thirdID[:], Seq: 1,
		Hlc: &pb.HLCTimestamp{WallNs: time.Now().UnixNano(), NodeId: thirdID[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: keyspace.DataPrefix + "third-origin"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	put("donor-second", nil)
	transport, err := NewWorkloadPeerTransport(peers[1], limits)
	if err != nil {
		t.Fatal(err)
	}
	start := func(node countedPumpTestNode) (stop func(), wait func(hlc.NodeID, uint64)) {
		t.Helper()
		var spool GraphSnapshotSpoolConfig
		if !receipts {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			spool = GraphSnapshotSpoolConfig{Directory: dir, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}
		}
		installer, err := NewSnapshotInstallerSelection(node.config.Receipts, spool, PeerPlaneConfig{ListenAddress: address},
			node.config.Cache, node.config.Search, node.data, node.primary, logger, node.certified)
		if err != nil {
			t.Fatal(err)
		}
		pump := NewReplicationPump(PeerConfig{Peers: []string{donorURL}, BackoffMin: 5 * time.Millisecond, BackoffMax: 20 * time.Millisecond},
			nil, node.config.Replication, transport, node.primary, nil, nil, logger, installer, node.certified)
		pumpCtx, cancelPump := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- pump.Run(pumpCtx) }()
		stop = sync.OnceFunc(func() {
			cancelPump()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("default Pump shutdown: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Errorf("default Pump did not stop: %+v", pump.Snapshot())
			}
		})
		t.Cleanup(stop)
		wait = func(id hlc.NodeID, want uint64) {
			t.Helper()
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				sequence, err := node.primary.CommittedOriginSequence(ctx, id)
				if err == nil && sequence == want {
					return
				}
				select {
				case <-ctx.Done():
					t.Fatalf("default Pump progress for %x = %d/%v, want %d; counted=%d legacy=%d snapshot=%d, state=%+v",
						id, sequence, err, want, counted.Load(), plain.Load(), snapshot.Load(), pump.Snapshot())
				case <-tick.C:
				}
			}
		}
		return stop, wait
	}
	stopInitial, waitInitial := start(receiver)
	waitInitial(donorID, 2)
	waitInitial(thirdID, 1)
	stopInitial()
	initialCounted := counted.Load()
	if initialCounted != 1 {
		t.Fatalf("initial default Pump opened %d counted RPCs", initialCounted)
	}
	receiver.close()

	var receipt *pb.MutationReceiptContext
	if receipts {
		capability, err := donor.primary.Public().GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
		if err != nil {
			t.Fatal(err)
		}
		id, err := mutationreceipt.NewID(donor.config.Receipts.Epoch, time.Now(), [24]byte{7})
		if err != nil {
			t.Fatal(err)
		}
		group := [16]byte{9}
		receipt = &pb.MutationReceiptContext{OperationIds: [][]byte{id.Bytes()}, LogicalCallId: group[:], Endpoint: capability.GetEndpoint()}
	}
	put("donor-third", receipt)
	put("donor-fourth", nil)
	retained, _, evicted := donor.data.MutationLogStats()
	if retained != 3 || evicted != 2 {
		t.Fatalf("donor must retain needed suffix after evicting the covered third Origin: retained=%d evicted=%d", retained, evicted)
	}

	receiver = openCountedPumpTestNode(t, receiverDir, receiverID, receipts, false, limits)
	for id, want := range map[hlc.NodeID]uint64{donorID: 2, thirdID: 1} {
		if got, err := receiver.primary.CommittedOriginSequence(ctx, id); err != nil || got != want {
			t.Fatalf("reopened frontier %x = %d/%v, want %d", id, got, err, want)
		}
	}
	stopReconnect, waitReconnect := start(receiver)
	waitReconnect(donorID, 4)
	waitReconnect(thirdID, 1)
	stopReconnect()
	if counted.Load() != initialCounted+1 || wrongProtocol.Load() != 0 || plain.Load() != 0 || snapshot.Load() != 0 {
		t.Fatalf("default native reconnect routes: counted=%d non-H2=%d legacy=%d snapshot=%d",
			counted.Load(), wrongProtocol.Load(), plain.Load(), snapshot.Load())
	}
	vertex, err := receiver.primary.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "donor-third"})
	if err != nil || vertex.GetVertex().GetString_() != "donor-third" {
		t.Fatalf("reconnected graph value = %v, %v", vertex, err)
	}
	if receipts {
		request := &pb.GetReceiptStatusRequest{OperationId: receipt.GetOperationIds()[0]}
		original, err := donor.primary.Public().GetReceiptStatus(ctx, request)
		replicated, replicaErr := receiver.primary.Public().GetReceiptStatus(ctx, request)
		if err != nil || replicaErr != nil || original.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			!proto.Equal(original.GetStatus(), replicated.GetStatus()) {
			t.Fatalf("reconnected original Receipt = %v/%v, receiver = %v/%v", original, err, replicated, replicaErr)
		}
	}
}

type countedPumpTestNode struct {
	config    *Config
	data      *dataruntime.ServingRuntime
	primary   *dataruntime.Executor
	certified runtimeCertified
	close     func()
}

func openCountedPumpTestNode(t *testing.T, directory string, id hlc.NodeID, receipts, fresh bool, limits NetConfig) countedPumpTestNode {
	t.Helper()
	config, err := NewConfig([]string{"LANTERN_AUTH_MODE=off", "LANTERN_NODE_ID=" + hex.EncodeToString(id[:])})
	if err != nil {
		t.Fatal(err)
	}
	config.Cache.DataDir = directory
	config.Search.Enabled = false
	config.MutationLog.Capacity = 3
	config.MutationLog.SubscriberBuffer = 2
	if receipts {
		mode := ReceiptModeRestart
		if fresh {
			mode = ReceiptModeFresh
		}
		config.Receipts = ReceiptConfig{Mode: mode, Epoch: mutationreceipt.Epoch{1}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 8 << 20}
	}
	data, closeRuntime, err := NewServingRuntime(config.Receipts, config.Cache, config.Search,
		config.MutationLog, config.Replication, config.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	close := sync.OnceFunc(closeRuntime)
	t.Cleanup(close)
	primary, replica := data.Executor().WithTombstoneTTL(time.Hour), data.Replication()
	certified, err := NewRuntimeCertified(data, primary, replica, limits)
	if err != nil {
		t.Fatal(err)
	}
	if receipts {
		if err := data.CertifyReceiptBackup(primary, replica); err != nil {
			t.Fatal(err)
		}
		if err := data.ActivatePublicReceipts(primary, replica); err != nil {
			t.Fatal(err)
		}
	}
	return countedPumpTestNode{config: config, data: data, primary: primary, certified: certified, close: close}
}

func countedPumpTestPeers(t *testing.T, ctx context.Context) (*listenerlaunch.Owner, string, [2]*PeerIdentityRuntime) {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	var donor *listenerlaunch.Owner
	var addresses [2]string
	var nodes [2]security.ProvisioningNode
	for i := range nodes {
		owner, err := listenerlaunch.Reserve(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(owner.Close)
		if i == 0 {
			donor = owner
		}
		_, addresses[i] = owner.Addresses()
		control := fmt.Sprintf("127.0.0.1:%d", 17000+i)
		nodes[i] = security.ProvisioningNode{
			Name: fmt.Sprintf("counted-%d", i), DataOrigin: "https://" + addresses[i],
			ControlListen: control, ControlOrigin: "https://" + control,
			StateDir: filepath.Join(dir, fmt.Sprint(i), "state"), RenewableDir: filepath.Join(dir, fmt.Sprint(i), "membership"),
		}
	}
	bundle := generatePeerTestProvisioning(t, now, nodes[:])
	var peers [2]*PeerIdentityRuntime
	for i := range peers {
		config, _ := writePeerTestIdentity(t, t.TempDir(), now, bundle.Nodes[i])
		peer, cleanup, err := NewPeerIdentityRuntime(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		peers[i] = peer
	}
	return donor, addresses[0], peers
}
