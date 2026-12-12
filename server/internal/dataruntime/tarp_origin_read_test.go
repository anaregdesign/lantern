package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func TestFreshPeerOriginRotationRespectsSharedVolume(t *testing.T) {
	t.Run("GraphOnly", func(t *testing.T) { testFreshPeerOriginRotation(t, false) })
	t.Run("Receipt", func(t *testing.T) { testFreshPeerOriginRotation(t, true) })
}

func testFreshPeerOriginRotation(t *testing.T, withReceipt bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	var runtime *ServingRuntime
	var executor *Executor
	if withReceipt {
		config := baselineRuntimeTestConfig(filepath.Join(dir, "receiver"))
		config.NamespaceFormat = keyspace.Version
		config.NodeID = hlc.NodeID{1}
		runtime, executor, _ = newActivatedReceiptServiceWithConfig(t, config)
	} else {
		runtime, executor = openNamespacedStoredPrefixRuntime(t, dir)
	}
	recovery := &runtime.tarp.recoveryOrigins
	recovery.delta = make([]OriginState, 0, 1)
	mutation := func(id hlc.NodeID, key string) *pb.Mutation {
		return &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: id[:], Seq: 1,
			Hlc: newHLC(runtime.clock.Now().WallNs, id), Op: &pb.MutationOp{
				Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: keyspace.DataPrefix + key, Value: &pb.Vertex_String_{String_: key},
				}}},
			}}
	}
	first, next := hlc.NodeID{2}, hlc.NodeID{3}
	if err := executor.ApplyMutation(ctx, mutation(first, "first")); err != nil {
		t.Fatal(err)
	}
	db := runtime.GraphStore()
	budget, fill := configureOriginRotationVolume(t, db)
	full := fill()

	original := mutation(next, "next")
	var receiptID []byte
	if withReceipt {
		config := baselineRuntimeTestConfig(filepath.Join(dir, "sender"))
		config.NamespaceFormat = keyspace.Version
		config.NodeID = next
		sender, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
		receipt := publicReceiptContext(t, sender, 0x7a, 1)
		receiptID = receipt.GetOperationIds()[0]
		if _, err := primary.Public().PutVertices(ctx, &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{{Key: "next", Value: &pb.Vertex_String_{String_: "next"}}},
			IfAbsent: true, ReceiptContext: receipt,
		}); err != nil {
			t.Fatal(err)
		}
		if err := sender.log.VisitRetained(func(entry mutationlog.Entry) error {
			original, _ = graphMutationFromLog(entry.Op)
			return nil
		}); err != nil || original.GetOp().GetReplicatedReceiptVertexPut() == nil {
			t.Fatalf("sender failed to publish a Receipt original: %v", err)
		}
	}
	prior, base := runtime.tarp.acknowledgedOrigins.Load(), recovery.base
	revision, entries := db.CommittedRevision(), runtime.log.Len()
	if err := executor.ApplyMutation(ctx, original); connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("fresh peer under full volume = %v", err)
	}
	pending := executor.pendingMutations[next][1]
	if pending == nil || pending.applied || pending.faulted ||
		executor.publicationFaultCount != 0 || db.CommittedRevision() != revision || runtime.log.Len() != entries ||
		runtime.tarp.acknowledgedOrigins.Load() != prior || recovery.base != base {
		t.Fatal("volume refusal changed the acknowledged cut or applied the queued original")
	}
	if withReceipt {
		if pending.receipt == nil || pending.localReceipt != nil {
			t.Fatal("volume refusal replaced the pending Receipt original with a local decision")
		}
	} else if !proto.Equal(pending.mutation, original) {
		t.Fatal("volume refusal changed the pending Graph original")
	}
	if got := budget.Observe(); got != (scratch.VolumeObservation{AccountedBytes: originRotationTestVolumeBytes, Refusals: 1}) {
		t.Fatalf("volume accounting after refusal = %+v", got)
	}
	request := &pb.GetVertexRequest{Key: "next"}
	if _, err := executor.Public().GetVertex(ctx, request); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("refused peer value became visible: %v", err)
	}

	full.Release()
	for range 2 {
		if err := executor.ApplyMutation(ctx, original); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := executor.Public().GetVertex(ctx, request); err != nil || got.GetVertex().GetString_() != "next" {
		t.Fatalf("peer retry value = %v, %v", got, err)
	}
	if db.CommittedRevision() <= revision || runtime.log.Len() != entries+1 || executor.pendingCount != 0 ||
		requireCommittedOriginSequence(t, executor, first) != 1 || requireCommittedOriginSequence(t, executor, next) != 1 {
		t.Fatal("peer retry did not publish the original exactly once")
	}
	if withReceipt {
		status, err := executor.Public().GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: receiptID})
		if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			status.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("peer retry Receipt = %v, %v", status, err)
		}
	}
	if got := budget.Observe(); got.AccountedBytes == 0 || got.Refusals != 1 ||
		recovery.base == base || recovery.base.volume == nil || recovery.rotationCleanup != nil {
		t.Fatalf("peer retry lost its selected charge or retained the obsolete image: %+v", got)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if got := budget.Observe(); got != (scratch.VolumeObservation{Refusals: 1}) {
		t.Fatalf("closing the runtime retained the selected Origin charge: %+v", got)
	}
}

const originRotationTestVolumeBytes = 32 << 20

func configureOriginRotationVolume(t *testing.T, db *graphstore.DB) (*scratch.VolumeBudget, func() *scratch.VolumeLease) {
	t.Helper()
	budget := scratch.NewVolumeBudget(originRotationTestVolumeBytes)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	volume, err := os.Open(db.Directory())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = volume.Close() })
	raw, err := volume.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	return budget, func() *scratch.VolumeLease {
		t.Helper()
		owned := budget.Observe().AccountedBytes
		if owned >= originRotationTestVolumeBytes {
			t.Fatalf("no free workspace to fill: %+v", budget.Observe())
		}
		lease, err := budget.ReserveConnection(t.Context(), raw, originRotationTestVolumeBytes-owned, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Release)
		return lease
	}
}

func TestTarpPublishedOriginsKeepTheirPinnedFrontier(t *testing.T) {
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	ctx := t.Context()
	put := func(key string) {
		t.Helper()
		if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	put("before")
	s.replicationCutMu.RLock()
	cut, err := s.pinPublishedOrigins(ctx)
	s.replicationCutMu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	defer cut.close()
	put("after")
	var older []OriginState
	if err := cut.visit(ctx, func(row OriginState) error { older = append(older, row); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(older) != 1 || older[0].Origin != rt.NodeID() || older[0].LastSeq != 1 {
		t.Fatalf("pinned origin result = %+v", older)
	}
	status, err := rt.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{})
	if err != nil || len(status.GetOrigins()) != 1 || status.GetOrigins()[0].GetLastSeq() != 2 {
		t.Fatalf("fresh PeerStatus = %v, %v", status, err)
	}
	id := rt.NodeID()
	if cursor, err := s.SubscribeResumeCursorContext(t.Context()); err != nil || cursor[hex.EncodeToString(id[:])] != 3 {
		t.Fatalf("fresh resume cursor = %v, %v", cursor, err)
	}
}

type resumeScanTestContext struct {
	context.Context
	check func()
}

func (c resumeScanTestContext) Err() error {
	c.check()
	return c.Context.Err()
}

func TestSubscribeResumeCursorCancellationReleasesBorrowedOriginCut(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, dir)
	want := make(map[string]uint64)
	for i := byte(0x21); i < 0x29; i++ {
		origin := hlc.NodeID{i}
		key := hex.EncodeToString(origin[:])
		mutation := &pb.Mutation{
			NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
			Hlc: newHLC(runtime.clock.Now().WallNs, origin),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: keyspace.DataPrefix + key},
			}}},
		}
		if err := executor.ApplyMutation(ctx, mutation); err != nil {
			t.Fatal(err)
		}
		want[key] = 2
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, executor = openNamespacedStoredPrefixRuntime(t, dir)

	check := func(t *testing.T) {
		t.Helper()
		var checks int
		probe := resumeScanTestContext{Context: t.Context(), check: func() { checks++ }}
		if got, err := executor.SubscribeResumeCursorContext(probe); err != nil || !maps.Equal(got, want) {
			t.Fatalf("complete Origin vector = %v/%v", got, err)
		}
		// Cancel the same scan between its first and last context checks.
		remaining := checks / 2
		cancelCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		probe = resumeScanTestContext{Context: cancelCtx, check: func() {
			remaining--
			if remaining == 0 {
				cancel()
			}
		}}
		got, err := executor.SubscribeResumeCursorContext(probe)
		if got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Origin scan exported a cursor: %v/%v", got, err)
		}
		if got, err := executor.SubscribeResumeCursorContext(t.Context()); err != nil || !maps.Equal(got, want) {
			t.Fatalf("subsequent complete Origin vector = %v/%v", got, err)
		}
	}

	t.Run("published Tarp cut", func(t *testing.T) {
		old, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = old.Close() }()
		check(t)
		if got := runtime.GraphStore().StorageObservation().GraphReadViews; got != 1 {
			t.Fatalf("only the independent read view should remain pinned, got %d", got)
		}
	})
	t.Run("independent recovery image", func(t *testing.T) {
		executor.replicationCutMu.Lock()
		executor.publicationFaultCount++
		executor.replicationCutMu.Unlock()
		if err := runtime.GraphStore().Close(); err != nil {
			t.Fatal(err)
		}
		check(t)
	})
}

func TestTarpPublishedOriginsRejectUnprovedCut(t *testing.T) {
	for _, scenario := range []string{"missing origin", "corrupt origin", "different relay"} {
		t.Run(scenario, func(t *testing.T) {
			rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
			ctx := t.Context()
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "kept"}}); err != nil {
				t.Fatal(err)
			}
			if err := rt.tarp.db.Update(func(gen uint64, snap *tarp.Snapshot, b *tarp.WriteBatch) error {
				key := tarpOriginKey(gen, rt.NodeID())
				switch scenario {
				case "missing origin":
					b.Delete(key)
				case "corrupt origin":
					b.Put(key, []byte{0})
				case "different relay":
					manifest, err := rt.tarp.readCut(snap, gen)
					if err != nil {
						return err
					}
					manifest.last++
					b.Put(tarpServiceKey(gen, tarpRelayManifest), manifest.encode(rt.namespaceFormat))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if status, err := rt.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{}); status != nil || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("unproved PeerStatus = %v, %v", status, err)
			}
			point := &pb.PeerStatusRequest{OriginScope: &pb.PeerStatusRequest_ResponderOriginOnly{ResponderOriginOnly: true}}
			if status, err := rt.Replication().PeerStatus(ctx, point); status != nil || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("unproved point PeerStatus = %v, %v", status, err)
			}
			if cursor, err := s.SubscribeResumeCursorContext(t.Context()); cursor != nil || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("unproved resume cursor = %v, %v", cursor, err)
			}
			if seq, err := s.CommittedOriginSequence(ctx, rt.NodeID()); seq != 0 || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("unproved committed origin = %d, %v", seq, err)
			}
			if finish, err := s.BeginSnapshotInstall(); finish != nil || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("Snapshot admitted an unproved Origin cut: %v, %v", finish != nil, err)
			}
		})
	}
}

func TestTarpGraphFirstLocalRefusalKeepsItsAdmittedOriginPoint(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	node := rt.NodeID()
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
		t.Fatal(err)
	}
	var admitted *tarpOriginWALAttempt
	var previous originRow
	writeOrigin := func(row originRow) {
		t.Helper()
		if err := rt.tarp.db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(tarpOriginKey(gen, node), encodeTarpOrigin(row.seq, row.hlc))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	func() {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		if s.stagedLocalVertexGraphLocked() != nil {
			t.Fatal("fixture requires the local Vertex graph-first path")
		}
		if err := s.prepareLocalMutationLocked(); err != nil {
			t.Fatal(err)
		}
		admitted = s.replicationCutMu.admittedOrigin
		if !admitted.owns(node[:], 2) || admitted.prior.view == nil {
			t.Fatal("ordinary local writer did not own its Origin cut before graph application")
		}
		previous = admitted.previous
		vertex := &pb.Vertex{Key: "applied-before-refusal"}
		items := []graphcache.VertexItem[string, *pb.Vertex]{{Key: vertex.GetKey(), Value: vertex}}
		stamp := s.clock.Now()
		outcomes, err := s.putVertexBatchAtCut(items, stamp, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		effect, err := s.localVertexPutEffectLocked(items, outcomes, stamp)
		if err != nil {
			t.Fatal(err)
		}
		refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refused graph-first WAL")}
		stage := rt.tarp.stage
		rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
			return refused
		}
		walErr := s.appendPreparedLocalMutationLocked(effect)
		rt.tarp.stage = stage
		var definite *mutationlog.DefiniteWALAbort
		if !errors.Is(walErr, refused) || !errors.As(walErr, &definite) {
			t.Fatalf("native graph-first WAL = %v, want definite refusal", walErr)
		}
		// Force any attempt to reconstruct the refused position from
		// current storage to fail, after the definite WAL outcome.
		changed := previous
		changed.hlc.Logical++
		writeOrigin(changed)
		_ = s.retainLocalGraphPublicationLocked(effect.Mutation, effect, nil, walErr)
		pending := s.pendingLocalMutation
		if pending == nil || !pending.applied || !pending.faulted || pending.originProof == nil ||
			pending.originProof.err != nil || pending.originProof.previous != previous {
			t.Fatalf("definite refusal lost its admitted preimage: %+v", pending)
		}
		if admitted.prior.view != nil || rt.tarp.uncertainOrigins.prior.view != nil {
			t.Fatal("definite refusal retained a historical pin")
		}
		if _, ok := rt.graph.GetVertex(vertex.GetKey()); !ok {
			t.Fatal("fixture did not apply its graph-first effect")
		}
	}()
	if s.replicationCutMu.admittedOrigin != nil {
		t.Fatal("publication handoff retained its Origin attempt")
	}
	writeOrigin(previous)
	var repair *tarpOriginWALAttempt
	stage := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		current := s.replicationCutMu.admittedOrigin
		if !current.owns(node[:], 2) || current.prior.view == nil || current.previous != previous ||
			(repair != nil && repair != current) {
			t.Fatal("local repair did not use one admitted prior through its original WAL")
		}
		repair = current
		return stage(ctx, gen, snap, batch, keys, writer)
	}
	func() {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		if err := s.prepareLocalMutationLocked(); err != nil {
			t.Fatal(err)
		}
		admitted = s.replicationCutMu.admittedOrigin
	}()
	rt.tarp.stage = stage
	if s.pendingLocalMutation != nil || s.LocalSeq(node) != 2 || repair == nil ||
		repair.prior.view != nil || repair == admitted || admitted.prior.view != nil {
		t.Fatal("retry did not finish the original effect and close the unused next cut")
	}
}

func TestTarpReceiptPeerReleasesEachAdmittedOriginCut(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sourceConfig := baselineRuntimeTestConfig(filepath.Join(dir, "source.db"))
	sourceConfig.NodeID = hlc.NodeID{0x39}
	source, primary, _ := newActivatedReceiptServiceWithConfig(t, sourceConfig)
	for i, key := range []string{"first-receipt", "second-receipt"} {
		if _, err := primary.PutVertices(ctx, &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{{Key: key, Value: &pb.Vertex_Nil{Nil: true}}},
			IfAbsent: true, ReceiptContext: publicReceiptContext(t, source, byte(0x62+i), 1),
		}); err != nil {
			t.Fatal(err)
		}
	}
	var received []*pb.Mutation
	if err := source.log.VisitRetained(func(entry mutationlog.Entry) error {
		mutation, ok := graphMutationFromLog(entry.Op)
		if !ok || mutation.GetOp().GetReplicatedReceiptVertexPut() == nil {
			return errors.New("missing Receipt Vertex Put relay frame")
		}
		received = append(received, mutation)
		return nil
	}); err != nil || len(received) != 2 {
		t.Fatalf("source produced %d Receipt mutations: %v", len(received), err)
	}

	targetConfig := sourceConfig
	targetConfig.Path = filepath.Join(dir, "target.db")
	targetConfig.NodeID = hlc.NodeID{0x42}
	target, replica, _ := newActivatedReceiptServiceWithConfig(t, targetConfig)
	if err := replica.ApplyMutation(ctx, received[1]); err != nil || replica.replicationCutMu.admittedOrigin != nil {
		t.Fatalf("buffered Receipt gap retained a cut: %v", err)
	}
	refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refused second Receipt")}
	original := target.tarp.stage
	defer func() { target.tarp.stage = original }()
	wantPrior := originRow{seq: 1, hlc: hlcFromProto(received[0].GetHlc())}
	var attempts []*tarpOriginWALAttempt
	var retry bool
	target.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		attempt := replica.replicationCutMu.admittedOrigin
		if attempt == nil || attempt.origin != sourceConfig.NodeID || attempt.prior.view == nil ||
			(attempt.next == 1 && attempt.previous != (originRow{})) ||
			(attempt.next == 2 && attempt.previous != wantPrior) {
			t.Fatal("Receipt WAL used an Origin cut other than its own admitted preimage")
		}
		if len(attempts) == 0 || attempts[len(attempts)-1] != attempt {
			attempts = append(attempts, attempt)
		}
		if attempt.next == 2 && !retry {
			return refused
		}
		return original(ctx, gen, snap, batch, keys, writer)
	}
	if err := replica.ApplyMutation(ctx, received[0]); !errors.Is(err, refused) || len(attempts) != 2 {
		t.Fatalf("two-entry Receipt drain = %v, attempts = %d", err, len(attempts))
	}
	if attempts[0].prior.view != nil || attempts[1].prior.view != nil || replica.replicationCutMu.admittedOrigin != nil {
		t.Fatal("the Receipt drain kept an Origin pin after release or definite refusal")
	}
	if seq, err := replica.CommittedOriginSequence(ctx, sourceConfig.NodeID); err != nil || seq != 1 {
		t.Fatalf("first Receipt Origin sequence after tail refusal = %d, %v", seq, err)
	}
	retry = true
	if err := replica.ApplyMutation(ctx, received[1]); err != nil || len(attempts) != 3 || attempts[2].prior.view != nil ||
		replica.replicationCutMu.admittedOrigin != nil || replica.pendingCount != 0 {
		t.Fatalf("Receipt retry did not release its exact preimage: %v", err)
	}
	if seq, err := replica.CommittedOriginSequence(ctx, sourceConfig.NodeID); err != nil || seq != 2 {
		t.Fatalf("repaired Receipt Origin sequence = %d, %v", seq, err)
	}
}

func TestTarpGraphFirstUncertainWriteTransfersThePreGraphOriginView(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	node := rt.NodeID()
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
		t.Fatal(err)
	}
	func() {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		if err := s.prepareLocalMutationLocked(); err != nil {
			t.Fatal(err)
		}
		attempt := s.replicationCutMu.admittedOrigin
		view := attempt.prior.view
		changed := attempt.previous
		changed.hlc.Logical++
		if err := rt.tarp.db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(tarpOriginKey(gen, node), encodeTarpOrigin(changed.seq, changed.hlc))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		vertex := &pb.Vertex{Key: "unreleased"}
		items := []graphcache.VertexItem[string, *pb.Vertex]{{Key: vertex.GetKey(), Value: vertex}}
		_, err := s.putLocalVerticesLocked(ctx, items, s.clock.Now(), false, nil)
		if !errors.Is(err, mutationlog.ErrWALIndeterminate) || !s.receiptCommitFaulted {
			t.Fatalf("unprovable WAL after graph apply = %v", err)
		}
		if attempt.prior.view != nil || rt.tarp.uncertainOrigins.prior.view != view {
			t.Fatal("uncertain graph-first WAL retained a different Origin cut")
		}
	}()
	if cursor, err := s.SubscribeResumeCursorContext(t.Context()); err != nil || len(cursor) != 1 || cursor[hex.EncodeToString(node[:])] != 2 {
		t.Fatalf("uncertain graph-first Origin cursor = %v, %v", cursor, err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if rt.tarp.uncertainOrigins.prior.view != nil {
		t.Fatal("shutdown retained the uncertain pre-graph Origin cut")
	}
}

func TestTarpGraphFirstPeerDrainsWithOneAdmittedOriginPerEntry(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	peer := hlc.NodeID{0xa2}
	first, second := observationMutation(peer, 1), observationMutation(peer, 2)
	first.GetOp().GetPutVertex().GetVertex().Key = "peer-first"
	second.GetOp().GetPutVertex().GetVertex().Key = "peer-second"
	if err := s.ApplyMutation(ctx, second); err != nil {
		t.Fatal(err)
	}
	if s.replicationCutMu.admittedOrigin != nil {
		t.Fatal("a queued gap retained an Origin cut")
	}
	wantPrior := originRow{seq: 1, hlc: hlcFromProto(first.GetHlc())}
	refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refused second peer WAL")}
	originalStage := rt.tarp.stage
	defer func() { rt.tarp.stage = originalStage }()
	var attempts []*tarpOriginWALAttempt
	var retry bool
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		attempt := s.replicationCutMu.admittedOrigin
		if attempt == nil || attempt.prior.view == nil || !attempt.owns(peer[:], attempt.next) {
			t.Fatal("peer WAL used no operation-owned preimage")
		}
		if len(attempts) == 0 || attempts[len(attempts)-1] != attempt {
			attempts = append(attempts, attempt)
		}
		prior, err := attempt.prior.origin(ctx, peer)
		if err != nil || prior != attempt.previous || prior.seq+1 != attempt.next {
			t.Fatalf("WAL entry %d preimage = %+v, %v", attempt.next, prior, err)
		}
		if err := originalStage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		if attempt.next == 2 && !retry {
			return refused
		}
		return nil
	}
	if err := s.ApplyMutation(ctx, first); !errors.Is(err, refused) {
		t.Fatalf("peer drain = %v, want second WAL refusal", err)
	}
	if len(attempts) != 2 || attempts[0].previous != (originRow{}) || attempts[1].previous != wantPrior ||
		attempts[0].prior.view != nil || attempts[1].prior.view != nil || s.replicationCutMu.admittedOrigin != nil {
		t.Fatalf("peer drain did not settle two independent Origin attempts: %+v", attempts)
	}
	pending := s.pendingMutations[peer][2]
	if pending == nil || pending.originProof == nil || pending.originProof.previous != wantPrior || !pending.applied {
		t.Fatalf("peer retry has no admitted preimage: %+v", pending)
	}
	retry = true
	if err := s.ApplyMutation(ctx, second); err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 3 || attempts[2].previous != wantPrior || attempts[2].prior.view != nil || len(s.pendingMutations[peer]) != 0 {
		t.Fatalf("peer retry did not release its verified cut: %+v", attempts)
	}
	if seq, err := s.CommittedOriginSequence(ctx, peer); err != nil || seq != 2 {
		t.Fatalf("repaired peer Origin sequence = %d, %v", seq, err)
	}
}

func TestTarpResumeCursorKeepsPublishedCutDuringFault(t *testing.T) {
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	ctx := t.Context()
	id := rt.NodeID()
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "kept"}}); err != nil {
		t.Fatal(err)
	}
	finish, err := s.BeginSnapshotInstall()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finish(false) })
	if rt.tarp.snapshotOrigins.prior.view == nil {
		t.Fatal("native Snapshot retained no published Origin cut")
	}
	// Inject a durable postimage whose visibility step has not run. A
	// recovering consumer must keep using the process's published frontier.
	stamp := rt.clock.Now()
	if err := rt.tarp.db.Update(func(gen uint64, snap *tarp.Snapshot, b *tarp.WriteBatch) error {
		manifest, err := rt.tarp.readCut(snap, gen)
		if err != nil {
			return err
		}
		manifest.last++
		b.Put(tarpOriginKey(gen, id), encodeTarpOrigin(2, stamp))
		b.Put(tarpServiceKey(gen, tarpRelayManifest), manifest.encode(rt.namespaceFormat))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a failure before marker release after a tentative mirror
	// postimage was installed. The prior cut is still the published owner.
	s.replicationCutMu.Lock()
	advanced := s.origins.Record(id, 2, stamp)
	s.replicationCutMu.Unlock()
	if !advanced {
		t.Fatal("could not construct a partially published Origin")
	}
	if cursor, err := s.SubscribeResumeCursorContext(t.Context()); err != nil || len(cursor) != 1 || cursor[hex.EncodeToString(id[:])] != 2 {
		t.Fatalf("faulted recovery cursor = %v, %v", cursor, err)
	}
	if seq, err := s.CommittedOriginSequence(ctx, id); err != nil || seq != 1 {
		t.Fatalf("faulted point read = %d, %v", seq, err)
	}
	if status, err := rt.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{}); status != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("faulted PeerStatus = %v, %v", status, err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if !rt.tarp.snapshotOrigins.closed || rt.tarp.snapshotOrigins.prior.view != nil {
		t.Fatal("shutdown retained the Snapshot Origin pin")
	}
}

func TestTarpResumeCursorUsesCurrentCutForCoveredGraphWALFaults(t *testing.T) {
	ctx := t.Context()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	peer, firstWrite, unrelated := hlc.NodeID{0xa1}, hlc.NodeID{0xa2}, hlc.NodeID{0xa3}
	peerFirst := observationMutation(peer, 1)
	if err := s.ApplyMutation(ctx, peerFirst); err != nil {
		t.Fatal(err)
	}
	refuse := func(origin hlc.NodeID, seq uint64, suffix string, id graphcache.ContribID) *pb.Mutation {
		t.Helper()
		tail, head := "tail-"+suffix, "head-"+suffix
		if _, err := s.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: tail, Head: head, Weight: 3}, ContribId: id[:],
		}); err != nil {
			t.Fatal(err)
		}
		mutation := &pb.Mutation{Origin: origin[:], Seq: seq, Hlc: newHLC(rt.clock.Now().WallNs, origin), Op: &pb.MutationOp{
			NoEndpointCreation: true,
			Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: tail, Head: head, Weight: 99}, ContribId: id[:],
			}},
		}}
		rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("test definite WAL refusal")}
		restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 3}}, rejected)
		err := s.ApplyMutation(ctx, mutation)
		restore()
		if !errors.Is(err, rejected) {
			t.Fatalf("peer Add = %v, want definite WAL rejection", err)
		}
		return mutation
	}
	peerRetry := refuse(peer, 2, "present", graphcache.ContribID{0xb1})
	firstRetry := refuse(firstWrite, 1, "absent", graphcache.ContribID{0xb2})
	for _, seq := range []uint64{1, 3, 2, 5} {
		next := observationMutation(unrelated, seq)
		next.GetOp().GetPutVertex().GetVertex().Key = "unrelated"
		if err := s.ApplyMutation(ctx, next); err != nil {
			t.Fatal(err)
		}
	}
	local := rt.NodeID()
	want := map[string]uint64{
		hex.EncodeToString(local[:]):     3,
		hex.EncodeToString(peer[:]):      2,
		hex.EncodeToString(unrelated[:]): 4,
	}
	check := func() {
		t.Helper()
		if cursor, err := s.SubscribeResumeCursorContext(t.Context()); err != nil || !maps.Equal(cursor, want) {
			t.Fatalf("resume cursor = %v, %v, want %v", cursor, err, want)
		}
	}
	check()
	if rt.tarp.snapshotOrigins.prior.view != nil {
		t.Fatal("graph-first recovery retained a historical pin")
	}

	// A held proof owns this row. The healthy rows in this same cursor
	// still need exact agreement with the acknowledged current frontier.
	prior := originRow{seq: 1, hlc: hlcFromProto(peerFirst.GetHlc())}
	s.replicationCutMu.Lock()
	s.origins.mu.Lock()
	s.origins.m[peer] = originRow{seq: 2, hlc: hlcFromProto(peerRetry.GetHlc())}
	s.origins.mu.Unlock()
	s.replicationCutMu.Unlock()
	check()
	s.replicationCutMu.Lock()
	s.origins.mu.Lock()
	s.origins.m[peer] = prior
	s.origins.mu.Unlock()
	s.replicationCutMu.Unlock()

	write := func(change func(uint64, *tarp.WriteBatch)) {
		t.Helper()
		if err := rt.tarp.db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			change(gen, batch)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	expectCorrupt := func() {
		t.Helper()
		if cursor, err := s.SubscribeResumeCursorContext(t.Context()); cursor != nil || connect.CodeOf(err) != connect.CodeDataLoss {
			t.Fatalf("unproved resume cursor = %v, %v", cursor, err)
		}
	}
	write(func(gen uint64, batch *tarp.WriteBatch) {
		batch.Delete(tarpOriginKey(gen, peer))
		batch.Put(tarpOriginKey(gen, firstWrite), encodeTarpOrigin(1, hlcFromProto(firstRetry.GetHlc())))
	})
	expectCorrupt()
	write(func(gen uint64, batch *tarp.WriteBatch) {
		batch.Delete(tarpOriginKey(gen, firstWrite))
		batch.Put(tarpOriginKey(gen, peer), encodeTarpOrigin(prior.seq, prior.hlc))
	})
	other, _ := s.origins.rowAndCount(unrelated)
	write(func(gen uint64, batch *tarp.WriteBatch) {
		altered := other.hlc
		altered.Logical++
		batch.Put(tarpOriginKey(gen, unrelated), encodeTarpOrigin(other.seq, altered))
	})
	expectCorrupt()

	// An unaccounted fault retains the existing ambiguity fallback.
	unknown := new(pendingMutation)
	s.replicationCutMu.Lock()
	s.markPublicationFault(unknown)
	s.replicationCutMu.Unlock()
	check()
	if seq, err := s.CommittedOriginSequence(ctx, unrelated); err != nil || seq != 3 {
		t.Fatalf("unaccounted fault peer sequence = %d, %v", seq, err)
	}
	s.replicationCutMu.Lock()
	s.clearPublicationFault(unknown)
	s.replicationCutMu.Unlock()
	write(func(gen uint64, batch *tarp.WriteBatch) {
		batch.Put(tarpOriginKey(gen, unrelated), encodeTarpOrigin(other.seq, other.hlc))
	})
	for _, retry := range []*pb.Mutation{peerRetry, firstRetry} {
		if err := s.ApplyMutation(ctx, retry); err != nil {
			t.Fatal(err)
		}
	}
	want[hex.EncodeToString(peer[:])] = 3
	want[hex.EncodeToString(firstWrite[:])] = 2
	check()
}

func TestTarpResumeCursorCoversTheLocalPendingWAL(t *testing.T) {
	ctx := t.Context()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	add := func(weight float32, id graphcache.ContribID) error {
		_, err := s.AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: weight}, ContribId: id[:],
		})
		return err
	}
	if err := add(3, graphcache.ContribID{0xb1}); err != nil {
		t.Fatal(err)
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("test definite WAL refusal")}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Effective: 5, Accepted: true}}, rejected)
	err := add(2, graphcache.ContribID{0xb2})
	restore()
	if !errors.Is(err, rejected) {
		t.Fatalf("local Add = %v, want definite WAL rejection", err)
	}
	id := rt.NodeID()
	key := hex.EncodeToString(id[:])
	if cursor, err := s.SubscribeResumeCursorContext(t.Context()); err != nil || len(cursor) != 1 || cursor[key] != 2 {
		t.Fatalf("pending local resume cursor = %v, %v", cursor, err)
	}
	prior, _ := s.origins.rowAndCount(id)
	write := func(stamp hlc.Timestamp) {
		t.Helper()
		if err := rt.tarp.db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(tarpOriginKey(gen, id), encodeTarpOrigin(prior.seq, stamp))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	altered := prior.hlc
	altered.Logical++
	write(altered)
	if cursor, err := s.SubscribeResumeCursorContext(t.Context()); cursor != nil || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("unproved local resume cursor = %v, %v", cursor, err)
	}
	write(prior.hlc)
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "after repair"}}); err != nil {
		t.Fatal(err)
	}
	if cursor, err := s.SubscribeResumeCursorContext(t.Context()); err != nil || len(cursor) != 1 || cursor[key] != 4 {
		t.Fatalf("repaired local resume cursor = %v, %v", cursor, err)
	}
}

func TestTarpReceiptRuntimeResumesOrdinaryGraphWALFromPublishedOrigins(t *testing.T) {
	ctx := t.Context()
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph"))
	config.NamespaceFormat = keyspace.Version
	runtime, replica, _ := newActivatedReceiptServiceWithConfig(t, config)
	image := &runtime.tarp.recoveryOrigins
	image.mu.Lock()
	if image.base == nil || len(image.delta) != 0 {
		image.mu.Unlock()
		t.Fatal("startup did not bind an independently readable Origin base")
	}
	initialBase := image.base
	image.delta = make([]OriginState, 0, 1)
	image.mu.Unlock()
	owner, disjoint := hlc.NodeID{0xc1}, hlc.NodeID{0xc2}
	wall := runtime.clock.Now().WallNs
	put := func(origin hlc.NodeID, seq uint64, tail, head string) *pb.Mutation {
		return &pb.Mutation{Origin: origin[:], Seq: seq, NamespaceFormat: keyspace.Version, Hlc: newHLC(wall+int64(seq), origin), Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{
				Tail: keyspace.DataPrefix + tail, Head: keyspace.DataPrefix + head, Weight: float32(seq),
			}}},
		}}
	}
	first := put(owner, 1, "tail", "head")
	if err := replica.ApplyMutation(ctx, first); err != nil {
		t.Fatal(err)
	}
	rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject ordinary Graph WAL")}
	stage := runtime.tarp.stage
	defer func() { runtime.tarp.stage = stage }()
	refuse := func(m *pb.Mutation, previous originRow) {
		t.Helper()
		var admitted *tarpOriginWALAttempt
		runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
			admitted = replica.replicationCutMu.admittedOrigin
			if admitted == nil || admitted.prior.view == nil || !admitted.owns(m.Origin, m.Seq) || admitted.previous != previous {
				t.Fatal("ordinary Graph WAL did not use the original admitted Origin point")
			}
			if err := stage(ctx, gen, snap, batch, keys, writer); err != nil {
				return err
			}
			return rejected
		}
		err := replica.ApplyMutation(ctx, m)
		runtime.tarp.stage = stage
		if !errors.Is(err, rejected) || admitted == nil || admitted.prior.view != nil || replica.replicationCutMu.admittedOrigin != nil {
			t.Fatalf("ordinary Graph WAL refusal = %v, admitted cut not released", err)
		}
		pending := replica.pendingMutations[owner][m.Seq]
		if pending == nil || !pending.applied || !pending.faulted || pending.receipt != nil ||
			pending.originProof == nil || pending.originProof.err != nil || pending.originProof.previous != previous {
			t.Fatalf("ordinary Graph WAL did not retain its exact applied owner: %+v", pending)
		}
	}
	second := put(owner, 2, "tail", "head")
	refuse(second, originRow{seq: 1, hlc: hlcFromProto(first.Hlc)})
	budget, fill := configureOriginRotationVolume(t, runtime.GraphStore())
	full := fill()
	newPeer := put(disjoint, 1, "other-tail", "other-head")
	if err := replica.ApplyMutation(ctx, newPeer); connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("new peer while an Original needs repair and the volume is full: %v", err)
	}
	if replica.publicationFaultCount != 1 || requireCommittedOriginSequence(t, replica, disjoint) != 0 {
		t.Fatal("fresh peer's refusal changed the committed cut or retained repair")
	}
	full.Release()
	if err := replica.ApplyMutation(ctx, newPeer); err != nil {
		t.Fatalf("disjoint peer advance: %v", err)
	}
	image.mu.RLock()
	rotated := image.base != initialBase && image.base.scratch == &image.scratch &&
		len(image.delta) == 1 && image.delta[0].Origin == disjoint
	image.mu.RUnlock()
	if reserved := image.scratch.reserved.Load(); !rotated || reserved != originRecoveryRecordBytes {
		t.Fatalf("bounded delta rotation reserved %d bytes, want %d for only its acknowledged base", reserved, originRecoveryRecordBytes)
	}
	want := map[string]uint64{
		hex.EncodeToString(owner[:]):    2,
		hex.EncodeToString(disjoint[:]): 2,
	}
	check := func() {
		t.Helper()
		if got, err := replica.SubscribeResumeCursorContext(t.Context()); err != nil || !maps.Equal(got, want) {
			t.Fatalf("resume cursor = %v, %v, want %v", got, err, want)
		}
		if seq, err := replica.CommittedOriginSequence(ctx, disjoint); err != nil || seq != 1 {
			t.Fatalf("disjoint committed Origin sequence = %d, %v", seq, err)
		}
	}
	if replica.origins.m != nil {
		t.Fatal("namespaced Receipt runtime retained an Origin projection")
	}
	check()
	full = fill()
	if err := replica.ApplyMutation(ctx, second); err != nil || replica.publicationFaultCount != 0 {
		t.Fatalf("original Graph WAL repair = %v, pending faults = %d", err, replica.publicationFaultCount)
	}
	if got := budget.Observe(); got.AccountedBytes < originRotationTestVolumeBytes || got.Refusals != 1 || image.base.volume == nil {
		t.Fatalf("Original repair lost its selected charge or retried fresh admission: %+v", got)
	}
	full.Release()
	want[hex.EncodeToString(owner[:])] = 3
	check()

	third := put(owner, 3, "tail", "head")
	refuse(third, originRow{seq: 2, hlc: hlcFromProto(second.Hlc)})
	if err := runtime.GraphStore().Close(); err != nil {
		t.Fatal(err)
	}
	// Both the Resume stream and disjoint point must use the independently
	// acknowledged cut after GraphStore no longer serves reads.
	check()
}

func TestReceiptBaselineOriginCutSeparatesDriftFromCorruption(t *testing.T) {
	runtime, executor := openTarpReceiptTestRuntime(t, t.TempDir(), baselineRuntimeTestConfig(""), true)
	ctx := t.Context()
	put := func(key string) {
		t.Helper()
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	pin := func(candidate []OriginState) receiptBaselineOriginObservation {
		t.Helper()
		var observed receiptBaselineOriginObservation
		if err := executor.withExclusiveCommittedView(func() error {
			cut, err := executor.pinPublishedOrigins(ctx)
			if err != nil {
				return err
			}
			defer cut.close()
			observed, err = executor.verifyReceiptBaselineOrigins(ctx, cut, nil, candidate, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return observed
	}
	confirm := func(observed receiptBaselineOriginObservation, candidate []OriginState) error {
		return executor.withExclusiveCommittedView(func() error {
			cut, err := executor.pinPublishedOrigins(ctx)
			if err != nil {
				return err
			}
			defer cut.close()
			_, err = executor.verifyReceiptBaselineOrigins(ctx, cut, &observed, candidate, nil)
			return err
		})
	}

	put("initial")
	initial := executor.OriginStates()
	observed := pin(initial)
	if err := runtime.tarp.db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		batch.Put(append(tarpServiceKey(gen, 0xf0), 'x'), []byte("unrelated service row"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := confirm(observed, initial); err != nil {
		t.Fatalf("unrelated durable revision changed the Origin observation: %v", err)
	}

	put("later")
	if err := confirm(observed, initial); !errors.Is(err, errReceiptBaselineInstallDrift) {
		t.Fatalf("new committed Origin row = %v, want retryable drift", err)
	}
	latest := executor.OriginStates()
	observed = pin(latest)
	if err := runtime.tarp.db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		row := latest[0]
		row.LastHLC.Logical++
		batch.Put(tarpOriginKey(gen, row.Origin), encodeTarpOrigin(row.LastSeq, row.LastHLC))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := confirm(observed, latest); connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("valid-encoded but unacknowledged Origin row = %v, want data loss", err)
	}
}

func TestOriginRecoveryImageProofReadsExactPointsAfterGraphCloses(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	low, mid, high := hlc.NodeID{0x11}, hlc.NodeID{0x22}, hlc.NodeID{0x33}
	put := func(id hlc.NodeID, seq uint64) OriginState {
		t.Helper()
		stamp := hlc.Timestamp{WallNs: runtime.clock.Now().WallNs, NodeID: id}
		m := &pb.Mutation{Origin: id[:], Seq: seq, Hlc: newHLC(stamp.WallNs, id), Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: hex.EncodeToString(id[:])}}},
		}}
		if err := executor.ApplyMutation(ctx, m); err != nil {
			t.Fatal(err)
		}
		return OriginState{Origin: id, LastSeq: seq, LastHLC: hlcFromProto(m.Hlc)}
	}
	oldLow, unchangedHigh := put(low, 1), put(high, 1)
	executor.replicationCutMu.RLock()
	cut, err := executor.pinPublishedOrigins(ctx)
	executor.replicationCutMu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	defer cut.close()
	before := cut.acknowledged.tarpOriginWitness
	imageDir := t.TempDir()
	var scratch originRecoveryScratch
	base, err := buildTestOriginRecovery(ctx, &scratch, imageDir, before, func(accept func(OriginState) error) error { return cut.visit(ctx, accept) })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = base.close() }()
	cut.close()

	updatedLow, addedMid := put(low, 2), put(mid, 1)
	after := runtime.tarp.acknowledgedOrigins.Load().tarpOriginWitness
	if err := runtime.GraphStore().Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.GraphStore().Read(); err == nil {
		t.Fatal("test still has a readable GraphStore")
	}
	if got, err := base.point(ctx, before, low); err != nil || got != oldLow {
		t.Fatalf("old independent point = %+v, %v", got, err)
	}
	if reserved := scratch.reserved.Load(); reserved != before.count*originRecoveryRecordBytes {
		t.Fatalf("initial recovery image reserved %d bytes for %d Origins", reserved, before.count)
	}
	if got, err := base.point(ctx, before, mid); err != nil || got != (OriginState{}) {
		t.Fatalf("old independent absence = %+v, %v", got, err)
	}
	if _, err := base.point(ctx, after, mid); !errors.Is(err, errInvalidTarpOriginProof) {
		t.Fatalf("old image admitted a newer acknowledgment: %v", err)
	}
	rotate := func(delta []OriginState) (*originRecoveryImage, error) {
		return buildTestOriginRecovery(ctx, &scratch, imageDir, after, func(emit func(OriginState) error) error {
			return base.visitMerged(ctx, delta, emit)
		})
	}
	forged := updatedLow
	forged.LastHLC.Logical++
	if bad, err := rotate([]OriginState{forged, addedMid}); bad != nil || !errors.Is(err, errInvalidTarpOriginProof) {
		t.Fatalf("rotation admitted an incorrect update: %v", err)
	}
	if reserved := scratch.reserved.Load(); reserved != before.count*originRecoveryRecordBytes {
		t.Fatalf("invalid successor retained scratch: %d bytes", reserved)
	}
	next, err := rotate([]OriginState{updatedLow, addedMid})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.close() }()
	if reserved := scratch.reserved.Load(); reserved != (before.count+after.count)*originRecoveryRecordBytes {
		t.Fatalf("old and new recovery images reserved %d bytes", reserved)
	}
	want := []OriginState{updatedLow, addedMid, unchangedHigh}
	index := 0
	if err := next.visit(ctx, after, func(row OriginState) error {
		if index >= len(want) || row != want[index] {
			t.Fatalf("rotated row %d = %+v", index, row)
		}
		index++
		return nil
	}); err != nil || index != len(want) {
		t.Fatalf("rotated stream returned %d rows: %v", index, err)
	}
	if got, err := base.point(ctx, before, low); err != nil || got != oldLow {
		t.Fatalf("rotation changed the old image: %+v, %v", got, err)
	}
	var first [originRecoveryRecordBytes]byte
	if _, err := next.file.ReadAt(first[:], 0); err != nil {
		t.Fatal(err)
	}
	if _, err := next.file.WriteAt(first[:], int64(originRecoveryRecordBytes)); err != nil {
		t.Fatal(err)
	}
	if got, err := next.point(ctx, after, mid); got != (OriginState{}) || !errors.Is(err, errInvalidTarpOriginProof) {
		t.Fatalf("same-size row replacement passed its point proof: %+v, %v", got, err)
	}
	if err := errors.Join(base.close(), base.close()); err != nil || scratch.reserved.Load() != after.count*originRecoveryRecordBytes {
		t.Fatalf("closing the predecessor released the wrong lease: %d bytes/%v", scratch.reserved.Load(), err)
	}
}

func TestOriginRecoveryStartupLeavesLegacyInEngineName(t *testing.T) {
	dir := t.TempDir()
	rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
	node := rt.NodeID()
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	owner, err := privatefile.CreateTemp(dir, originRecoveryScratchPrefix)
	if err != nil {
		t.Fatal(err)
	}
	const oldPayload = "legacy in-engine scratch"
	if _, err := owner.WriteString(oldPayload); err != nil {
		_ = owner.Close()
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err := graphstore.OpenExisting(t.Context(), dir, node); !errors.Is(err, tarp.ErrCorrupt) {
		if db != nil {
			_ = db.Close()
		}
		t.Fatalf("Full accepted the unknown engine name: %v", err)
	}
	if got, err := os.ReadFile(owner.Name()); err != nil || string(got) != oldPayload {
		t.Fatalf("old in-engine file was removed or changed: %q, %v", got, err)
	}
}
