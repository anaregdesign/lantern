package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"sort"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/tarp"
)

type cancelOnBatch struct {
	noopHotPathMetrics
	operation string
	cancel    context.CancelFunc
}

func (m cancelOnBatch) OnBatch(op string, _ int) {
	if op == m.operation {
		m.cancel()
	}
}

func rejectGraphStageAfterRowsForTest(rt *ServingRuntime, refusal error) func() {
	write := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := write(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return refusal
	}
	return func() { rt.tarp.stage = write }
}

func holdPeerProtectedAddForTest(
	t *testing.T, rt *ServingRuntime, s *Executor, pair graphstore.EdgeKey[string], sourceOnly bool, refused error,
) *pb.Mutation {
	t.Helper()
	addOrigin, addID := hlc.NodeID{2}, graphcache.ContribID{5}
	stamp := rt.clock.Now().WallNs
	add := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: addOrigin[:], Seq: 1, Hlc: newHLC(stamp, addOrigin),
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: pair.Tail, Head: pair.Head, Weight: 3}, ContribId: addID[:],
		}}},
	}
	effective := float32(3)
	if sourceOnly {
		effective += 2
	}
	restore := rejectStoredAddStage(t, rt, []graphcache.EdgeAddOutcome{{Accepted: true, Effective: effective}}, refused)
	err := retainPeerGraphOriginalForTest(t, s, add)
	restore()
	held := s.provedPeerGraphOwner(addOrigin)
	if !errors.Is(err, refused) || held == nil {
		t.Fatalf("fixture did not retain a protected Add: %+v/%v", held, err)
	}
	effect, ok := held.walOp.(*graphAddEffectEnvelope)
	if !ok || !effect.ownedRows.PreservesEndpoints() || effect.ownedRows.PreservesEndpointIncidence() != sourceOnly {
		t.Fatalf("fixture did not establish requested protected custody: %T", held.walOp)
	}
	return add
}

// Establish an applied C2 on an absent pair explicitly. A fresh point write
// can refuse without creating the earlier C2 repair owner required by the test.
func holdPeerFloorOnlyContributionDeleteForTest(
	t *testing.T, rt *ServingRuntime, s *Executor, live, absent graphstore.EdgeKey[string], refused error,
) (add, deletion *pb.Mutation) {
	t.Helper()
	add = holdPeerProtectedAddForTest(t, rt, s, live, true, refused)
	if err := s.ApplyMutation(t.Context(), add); err != nil {
		t.Fatal(err)
	}
	deleteOrigin, deleteID := hlc.NodeID{3}, graphcache.ContribID{6}
	stamp := rt.clock.Now().WallNs
	deletion = &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: deleteOrigin[:], Seq: 1, Hlc: newHLC(stamp, deleteOrigin),
		TombstoneExpiration: timestamppb.New(time.Unix(0, stamp).Add(time.Hour)),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContribution{DeleteEdgeContribution: &pb.DeleteEdgeContributionRequest{
			Tail: absent.Tail, Head: absent.Head, ContribId: deleteID[:],
		}}},
	}
	restore := rejectGraphStageAfterRowsForTest(rt, refused)
	err := retainPeerGraphOriginalForTest(t, s, deletion)
	restore()
	held := s.provedPeerGraphOwner(deleteOrigin)
	if !errors.Is(err, refused) || held == nil || s.publicationFaultCount != 1 {
		t.Fatalf("fixture did not retain the applied point Delete Original: %+v/%v", held, err)
	}
	return add, deletion
}

// retainLocalVertexOriginalForTest uses the graph-first staged handoff still
// supported by the embedded runtime. The caller supplies the WAL refusal.
// This lets recovery tests start with a real applied Original on their native
// fixture while exercising normal serving entry points for all later writes.
func retainLocalVertexOriginalForTest(t testing.TB, executor *Executor, request *pb.PutVertexRequest) error {
	t.Helper()
	vertex := proto.Clone(request.GetVertex()).(*pb.Vertex)
	if executor.namespaceFormat == keyspace.Version {
		key, err := keyspace.LogicalKey(vertex.GetKey()).Encode()
		if err != nil {
			t.Fatal(err)
		}
		vertex.Key = string(key)
	}
	expiration, err := checkedVertexExpiration(vertex)
	if err != nil {
		t.Fatal(err)
	}
	gate := executor.lockPublicationGate("local_put", false)
	defer gate.Unlock()
	executor.inheritGraphReadCutLocked()
	if err := executor.prepareLocalMutationLocked(); err != nil {
		return err
	}
	graph := executor.stagedLocalVertexGraphLocked()
	if graph == nil {
		t.Fatal("retained Vertex Put requires an exact native graph writer")
	}
	publication := &stagedPublication{service: executor}
	defer publication.leave()
	items := []graphcache.VertexItem[string, *pb.Vertex]{{Key: vertex.GetKey(), Value: vertex, Expiration: expiration}}
	_, err = executor.putStagedLocalVerticesLocked(t.Context(), graph, items, []string{vertex.GetKey()}, executor.clock.Now(), request.GetIfAbsent(), nil, publication)
	return err
}

// retainPeerGraphOriginalForTest establishes an already accepted Graph write
// for recovery tests. The peer entry admits its immutable queue payload and
// the caller's WAL refusal. If the serving transaction rolls back, the fixture
// explicitly transfers a staged replay of those rows to the repair owner.
func retainPeerGraphOriginalForTest(t testing.TB, executor *Executor, mutation *pb.Mutation) error {
	t.Helper()
	ctx := t.Context()
	refusal := executor.ApplyMutation(ctx, mutation)
	var definite *mutationlog.DefiniteWALAbort
	if !errors.As(refusal, &definite) {
		t.Fatalf("peer graph fixture requires a definite WAL refusal: %v", refusal)
	}
	origin, seq := hlc.NodeID(mutation.GetOrigin()), mutation.GetSeq()
	gate := executor.lockPublicationGate("remote_apply", false)
	defer gate.Unlock()
	pending := executor.pendingMutations[origin][seq]
	if pending == nil || !proto.Equal(pending.mutation, mutation) {
		t.Fatalf("peer graph fixture lost its admitted delivery: %+v", pending)
	}
	if pending.applied && pending.faulted {
		return refusal // A supported dirty path already retained the Original.
	}
	name, items := replicatedEdgeAddItems(pending.mutation)
	graph := executor.storedEdgeGraphLocked()
	var pendingEndpoints map[string]struct{}
	if graph == nil && len(items) != 0 {
		graph = executor.dirtyGraphOnlyStoredEdgeGraphLocked()
		if graph == nil || !graph.StorageBoundTo(executor.runtime.GraphStore()) {
			t.Fatal("peer Add fixture does not own a selected preimage")
		}
		pendingEndpoints = edgeWriteEndpointSet(items)
	}
	if graph == nil || !graph.UsesSettledUnprojectedEdgeHeaders() || pending.applied || pending.faulted {
		t.Fatal("peer graph fixture does not own a staged publication cut")
	}
	if err := executor.admitOriginWrite(ctx, origin, seq-1, true); err != nil {
		t.Fatal(err)
	}
	executor.receiptOriginCutMu.Lock()
	defer executor.receiptOriginCutMu.Unlock()
	stamp := hlcFromProto(pending.mutation.GetHlc())
	switch pending.mutation.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex, *pb.MutationOp_PutVertices, *pb.MutationOp_ReplicatedPutVertices:
		if err := executor.applyQueuedGraphMutation(ctx, origin, seq, pending); err != nil {
			t.Fatalf("apply accepted Vertex Put: %v", err)
		}
		if effect, ok := pending.walOp.(*graphPutEffectEnvelope); !ok || effect.ownedVertices == nil {
			t.Fatalf("peer Vertex Put fixture has no exact repair owner: %T", pending.walOp)
		}
		executor.markGraphWALPublicationFault(pending, refusal)
		return refusal
	case *pb.MutationOp_DeleteEdgeContribution, *pb.MutationOp_DeleteEdgeContributions:
		if err := executor.applyQueuedGraphMutation(ctx, origin, seq, pending); err != nil {
			t.Fatalf("apply accepted Contribution Delete: %v", err)
		}
		if effect, ok := pending.walOp.(*graphDeleteEffectEnvelope); !ok || !effect.contributionRows.FloorOnly() {
			t.Fatalf("peer Contribution Delete fixture has no exact floor-only repair owner: %T", pending.walOp)
		}
		executor.markGraphWALPublicationFault(pending, refusal)
		return refusal
	case *pb.MutationOp_DeleteVertex:
		expiration, err := executor.validateIncomingTombstoneExpiration(pending.mutation)
		if err != nil {
			t.Fatal(err)
		}
		keys := []string{pending.mutation.GetOp().GetDeleteVertex().GetKey()}
		outcomes, absence, err := graph.TryApplyGraphOnlyPeerVertexDeletes(ctx, keys, stamp, expiration)
		if err != nil || absence == nil {
			t.Fatalf("peer Vertex Delete fixture has no exact repair owner: %v", err)
		}
		effect, err := newOwnedGraphDeleteEffectEnvelope(pending.mutation, outcomes.AcceptedIndexes())
		if err != nil {
			t.Fatal(err)
		}
		if expiration.IsZero() {
			effect.vertexAbsence = absence
		} else {
			floor := graphstore.Floor{HLC: stamp, Expiration: expiration}
			effect.ownedVertices = storedVertexTombstoneEffects(vertexDeleteWALKeys(keys, outcomes), floor, absence)
		}
		pending.applied, pending.opName, pending.walOp = true, "DeleteVertex", effect
		executor.markGraphWALPublicationFault(pending, refusal)
		return refusal
	case *pb.MutationOp_PutEdge, *pb.MutationOp_PutEdges, *pb.MutationOp_ReplicatedPutEdges:
		name, items, err := replicatedEdgePutItems(pending.mutation.GetOp())
		if err != nil {
			t.Fatal(err)
		}
		stage, err := graph.BeginStoredPeerEdgePuts(ctx, items, stamp)
		if err != nil || stage == nil {
			t.Fatalf("stage accepted Edge Put: %v", err)
		}
		defer stage.Abort()
		effect, err := newOwnedGraphPutEffectEnvelope(pending.mutation, stage.Result())
		if err != nil {
			t.Fatal(err)
		}
		effect.ownedReset = stage.RetainForRepair()
		if len(effect.ownedReset) == 0 {
			t.Fatal("peer Put fixture has no exact repair owner")
		}
		stage.Commit()
		executor.retainReplicatedEdgeReset(pending, name, effect, refusal)
		return refusal
	}
	var stage *graphcache.EdgeAddTransaction[string, *pb.Vertex]
	var ordinary bool
	var err error
	if pendingEndpoints != nil {
		disjoint := executor.canStageDisjointEdgeEndpointsLocked(pendingEndpoints)
		stage, ordinary, err = executor.preparePendingGraphOnlyEdgeAppend(ctx, graph, items, stamp, nil, pendingEndpoints, disjoint, false)
	} else {
		stage, err = graph.TryStoredEdgeAppend(ctx, items, stamp, nil)
	}
	if err != nil || stage == nil {
		t.Fatalf("stage accepted Original: %v", err)
	}
	defer stage.Abort()
	effect, err := buildGraphAddEffectEnvelope(pending.mutation, stage.Result(), false)
	if err != nil {
		t.Fatal(err)
	}
	if ordinary {
		effect.addStorage, err = stage.RetainOrdinaryStoredAppend()
		if err != nil || !effect.addStorage.Floors.HasWriteScope() {
			t.Fatalf("peer Add fixture has no ordinary repair owner: %v", err)
		}
	} else {
		retain := stage.RetainGraphOnlyStoredEdgeAppend
		if executor.runtime.ReceiptsEnabled() {
			retain = stage.TryRetainScopedStoredEdgeAppend
		}
		if retained, err := retain(); err != nil || !retained {
			t.Fatalf("peer Add fixture has no exact repair owner: %t/%v", retained, err)
		}
		effect.ownedRows = stage.StoredEdgeAddOwner()
	}
	stage.Commit()
	pending.applied, pending.opName, pending.walOp = true, name, effect
	executor.markGraphWALPublicationFault(pending, refusal)
	return refusal
}

func requireTarpPeerOriginFrontier(t *testing.T, runtime *ServingRuntime) []*pb.OriginState {
	t.Helper()
	status, err := runtime.Replication().PeerStatus(t.Context(), &pb.PeerStatusRequest{
		NamespaceFormat: runtime.DataNamespaceFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return status.GetOrigins()
}

func foldTestOriginRecovery(t *testing.T, rt *ServingRuntime) {
	t.Helper()
	owner := &rt.tarp.recoveryOrigins
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if err := owner.rotate(t.Context(), rt.tarp.db.Directory(), nil, false); err != nil {
		t.Fatal(err)
	}
}

func buildTestOriginRecovery(ctx context.Context, scratch *originRecoveryScratch, dir string, witness tarpOriginWitness, source func(func(OriginState) error) error) (*originRecoveryImage, error) {
	builder, err := scratch.newBuilder(ctx, dir, witness, nil, false)
	if err != nil {
		return nil, err
	}
	defer builder.close()
	if err := source(func(row OriginState) error { return builder.add(ctx, row) }); err != nil {
		return nil, err
	}
	return builder.finish(ctx)
}

func testStartupPeerOrigin(i int, wall int64, key string) *pb.Mutation {
	id := hlc.NodeID{0x42, byte(i >> 8), byte(i)}
	return &pb.Mutation{
		NamespaceFormat: keyspace.Version, Origin: id[:], Seq: 1, Hlc: newHLC(wall+int64(i), id),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: keyspace.DataPrefix + key, Value: &pb.Vertex_Int64{Int64: int64(i)}},
		}}},
	}
}

func openCertifiedReceiptGraph(t *testing.T, cfg ReceiptDatabaseConfig) (*ServingRuntime, *Executor) {
	t.Helper()
	ctx := t.Context()
	db, err := graphstore.OpenExisting(ctx, cfg.Path, cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
	if err := cfg.ConfigureGraph(graph); err != nil {
		t.Fatal(err)
	}
	stage, err := restoreGraphStorage(ctx, graph, db, graph.RestoreReceiptStorageWithConnectedOmission)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	svc, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
	if err := rt.CertifyInstallation(svc, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.CertifyReceiptBackup(svc, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.ActivatePublicReceipts(svc, replication); err != nil {
		t.Fatal(err)
	}
	return rt, svc
}

type publicationReleaseObserver struct {
	testPublicationObserver
	category string
	released chan struct{}
}

func (o *publicationReleaseObserver) OnPublicationGate(category string, _, _, _ time.Duration) {
	if category == o.category {
		select {
		case o.released <- struct{}{}:
		default:
		}
	}
}

type searchAdmissionObservedContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *searchAdmissionObservedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func holdTestSearchPublication(t *testing.T, ctx context.Context, reader *tarpDiskSearchReader) func() {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- reader.publishBase(ctx, func() error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("refresh stopped before publication: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return sync.OnceFunc(func() {
		close(release)
		if err := <-done; err != nil && ctx.Err() == nil {
			t.Error(err)
		}
	})
}

// completeTestPublicationInterval exercises the gate's certificate transition,
// including in tests that deliberately publish no graph or log mutation.
func completeTestPublicationInterval(t testing.TB, svc *Executor) {
	t.Helper()
	svc.replicationCutMu.Lock()
	defer svc.replicationCutMu.Unlock()
	if svc.replicationCutMu.readCertificate.Load() != activePublicationCertificate {
		t.Error("exclusive publication interval did not activate the read certificate")
	}
}

func receiptBenchmarkContext(
	b testing.TB,
	runtime *ServingRuntime,
	issued time.Time,
	sequence uint64,
) *pb.MutationReceiptContext {
	b.Helper()
	var randomness [24]byte
	randomness[0] = 1
	binary.BigEndian.PutUint64(randomness[16:], sequence+1)
	id, err := mutationreceipt.NewID(runtime.receipt.epoch, issued, randomness)
	if err != nil {
		b.Fatal(err)
	}
	group := mutationreceipt.GroupID{1}
	binary.BigEndian.PutUint64(group[8:], sequence+1)
	nodeID := runtime.clock.NodeID()
	return &pb.MutationReceiptContext{
		OperationIds:  [][]byte{id.Bytes()},
		LogicalCallId: append([]byte(nil), group[:]...),
		Endpoint: &pb.ReceiptEndpoint{
			NodeId:     append([]byte(nil), nodeID[:]...),
			Generation: append([]byte(nil), runtime.receipt.generation[:]...),
		},
	}
}

func canonicalizeReceiptReplicationSnapshot(snapshot *graphcache.ReplicationSnapshot[string, *pb.Vertex]) {
	sort.Slice(snapshot.Graph.Vertices, func(i, j int) bool {
		return snapshot.Graph.Vertices[i].Key < snapshot.Graph.Vertices[j].Key
	})
	sort.Slice(snapshot.Graph.Edges, func(i, j int) bool {
		left, right := snapshot.Graph.Edges[i], snapshot.Graph.Edges[j]
		if left.Tail != right.Tail {
			return left.Tail < right.Tail
		}
		return left.Head < right.Head
	})
	for i := range snapshot.Graph.Edges {
		sort.Slice(snapshot.Graph.Edges[i].Contributions, func(left, right int) bool {
			return bytes.Compare(
				snapshot.Graph.Edges[i].Contributions[left].ContribID[:],
				snapshot.Graph.Edges[i].Contributions[right].ContribID[:],
			) < 0
		})
	}
	sort.Slice(snapshot.Barriers.Vertices, func(i, j int) bool {
		return snapshot.Barriers.Vertices[i].Key < snapshot.Barriers.Vertices[j].Key
	})
	sort.Slice(snapshot.Barriers.Edges, func(i, j int) bool {
		left, right := snapshot.Barriers.Edges[i], snapshot.Barriers.Edges[j]
		if left.Tail != right.Tail {
			return left.Tail < right.Tail
		}
		return left.Head < right.Head
	})
	sort.Slice(snapshot.Tombstones.Vertices, func(i, j int) bool {
		return snapshot.Tombstones.Vertices[i].Key < snapshot.Tombstones.Vertices[j].Key
	})
	sort.Slice(snapshot.Tombstones.Edges, func(i, j int) bool {
		left, right := snapshot.Tombstones.Edges[i], snapshot.Tombstones.Edges[j]
		if left.Tail != right.Tail {
			return left.Tail < right.Tail
		}
		return left.Head < right.Head
	})
}

func waitReceiptTest[T any](t *testing.T, label string, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		var zero T
		return zero
	}
}

func beginSnapshotInstallDuringSend(t *testing.T, svc *Executor) func(bool) {
	t.Helper()
	type result struct {
		finish func(bool)
		err    error
	}
	done := make(chan result, 1)
	go func() {
		finish, err := svc.BeginSnapshotInstall()
		done <- result{finish: finish, err: err}
	}()
	got := waitReceiptTest(t, "Snapshot admission during off-lock Send", done)
	if got.err != nil {
		t.Fatal(got.err)
	}
	return got.finish
}

func validReceiptOperationIDForTest(t *testing.T, seed byte) []byte {
	t.Helper()
	id, err := mutationreceipt.NewID(
		mutationreceipt.Epoch{0x71},
		time.Unix(1_700_000_000, 0),
		[24]byte{seed},
	)
	if err != nil {
		t.Fatal(err)
	}
	return id.Bytes()
}

func mustRetainedPayloads(t testing.TB, log *mutationlog.Log) []mutationlog.Entry {
	t.Helper()
	var result []mutationlog.Entry
	if err := log.VisitRetained(func(entry mutationlog.Entry) error {
		result = append(result, entry)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return result
}

func assertPublishedRelayStorageBytes(t *testing.T, rt *ServingRuntime) uint64 {
	t.Helper()
	var expected uint64
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		cut, err := rt.tarp.readCut(view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		_, hi := tarp.PrefixRange(tarpServiceKey(view.Generation, tarpRelayEntry))
		lo := tarpEntryKey(view.Generation, cut.first)
		for row, err := range view.Snapshot.ScanRange(t.Context(), lo, hi) {
			if err != nil {
				return err
			}
			expected += uint64(len(row.Key) + len(row.Value))
			if rt.tarp.requiresOriginRecovery() {
				pos := binary.BigEndian.Uint64(row.Key[len(lo)-8:])
				reverseKey := tarpOriginalPositionKey(view.Generation, pos)
				identity, err := view.Snapshot.Get(reverseKey)
				if err != nil {
					return err
				}
				forwardKey := tarpOriginalKey(view.Generation, identity)
				content, err := view.Snapshot.Get(forwardKey)
				if err != nil {
					return err
				}
				expected += uint64(len(reverseKey) + len(identity) + len(forwardKey) + len(content))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := rt.MutationLogRetainedStorageBytes(); got != expected {
		t.Fatalf("published relay storage = %d bytes, durable suffix has %d bytes", got, expected)
	}
	return expected
}

func mustMutationLogEntry(t *testing.T, log *mutationlog.Log, seq uint64) mutationlog.Entry {
	t.Helper()
	entries, cancel, err := log.Subscribe(seq)
	if err != nil {
		t.Fatalf("Subscribe(%d): %v", seq, err)
	}
	defer func() { _ = cancel() }()
	select {
	case entry := <-entries:
		if entry.Seq != seq {
			t.Fatalf("log entry seq = %d, want %d", entry.Seq, seq)
		}
		return entry
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out reading log entry %d", seq)
		return mutationlog.Entry{}
	}
}

func mustGraphMutation(t *testing.T, op mutationlog.MutationOp) *pb.Mutation {
	t.Helper()
	mutation, ok := graphMutationFromLog(op)
	if !ok {
		t.Fatalf("graph mutation unavailable from %T", op)
	}
	return mutation
}

func receiptVertexWALItemsWire(arm protowire.Number, count int, item []byte) []byte {
	call := make([]byte, 0, count*(len(item)+2))
	for range count {
		call = protowire.AppendTag(call, protowire.Number(receiptVertexItemsField), protowire.BytesType)
		call = protowire.AppendBytes(call, item)
	}
	op := protowire.AppendTag(nil, arm, protowire.BytesType)
	op = protowire.AppendBytes(op, call)
	mutation := protowire.AppendTag(nil, 4, protowire.BytesType)
	return protowire.AppendBytes(mutation, op)
}

func receiptVertexWALMalformedItemWire(arm protowire.Number) []byte {
	call := protowire.AppendTag(nil, protowire.Number(receiptVertexItemsField), protowire.BytesType)
	call = append(call, 0x80)
	op := protowire.AppendTag(nil, arm, protowire.BytesType)
	op = protowire.AppendBytes(op, call)
	mutation := protowire.AppendTag(nil, 4, protowire.BytesType)
	return protowire.AppendBytes(mutation, op)
}

func receiptVertexDeleteRecoveryEnvelope(
	t *testing.T,
	config mutationreceipt.Config,
	originByte byte,
	originSequence uint64,
	wallNS int64,
	expiration time.Time,
	keys []string,
	acceptedIndexes ...int,
) *vertexDeleteReceiptEnvelope {
	t.Helper()
	issued := time.Unix(0, wallNS).UTC().Truncate(time.Millisecond)
	var origin hlc.NodeID
	for i := range origin {
		origin[i] = originByte
	}
	stamp := hlc.Timestamp{WallNs: issued.UnixNano(), NodeID: origin}
	store, err := mutationreceipt.New(config)
	if err != nil {
		t.Fatal(err)
	}
	group := mutationreceipt.GroupID{originByte}
	receipts := make([]mutationreceipt.Receipt, len(keys))
	for i, key := range keys {
		id, err := mutationreceipt.NewID(
			config.Epoch,
			issued,
			[24]byte{originByte, byte(i + 1)},
		)
		if err != nil {
			t.Fatal(err)
		}
		receipts[i] = mutationreceipt.Receipt{
			Intent: mutationreceipt.Intent{
				ID: id, Group: group, Index: uint32(i), Count: uint32(len(keys)),
				Kind: mutationreceipt.DeleteVertex, Digest: vertexDeleteDigest(key),
			},
			Result: []byte{0}, DeadlineMillis: issued.Add(config.Retention).UnixMilli(),
		}
	}
	accepted := make([]graphcache.IndexedVertexDelete[string], len(acceptedIndexes))
	for i, index := range acceptedIndexes {
		if index < 0 || index >= len(keys) {
			t.Fatalf("accepted index %d is outside %d recovery keys", index, len(keys))
		}
		accepted[i] = graphcache.IndexedVertexDelete[string]{
			Index: index,
			Key:   keys[index],
		}
	}
	envelope := &vertexDeleteReceiptEnvelope{
		Origin: origin, OriginSeq: originSequence, HLC: stamp,
		Epoch: config.Epoch, PolicyFingerprint: store.PolicyFingerprint(),
		TombstoneExpiration: expiration,
		OriginalKeys:        append([]string(nil), keys...),
		Accepted:            accepted,
		Receipts:            receipts,
	}

	if err := validateReceiptVertexDeleteWALEntry(mutationlog.Entry{
		Seq: 1, HLC: stamp, Op: envelope,
	}); err != nil {
		t.Fatalf("invalid Vertex Delete recovery fixture: %v", err)
	}
	return envelope
}

func insertReceiptSnapshotFrames(
	frames []*pb.SnapshotResponse,
	index int,
	additions ...*pb.SnapshotResponse,
) []*pb.SnapshotResponse {
	tail := append([]*pb.SnapshotResponse(nil), frames[index:]...)
	frames = append(frames[:index], additions...)
	return append(frames, tail...)
}

func mustRetiredCatalogSnapshot(
	t testing.TB,
	active mutationreceipt.Config,
	highWaterMillis int64,
	seed byte,
) (mutationreceipt.RetiredCatalogSnapshot, mutationreceipt.ID) {
	t.Helper()
	retiredEpoch := mutationreceipt.Epoch{seed}
	if retiredEpoch == active.Epoch {
		retiredEpoch[1] = 1
	}
	policy := mutationreceipt.Config{
		Epoch:          retiredEpoch,
		Retention:      2 * time.Hour,
		MaxEntries:     active.MaxEntries,
		MaxBytes:       active.MaxBytes,
		ClockHighWater: time.UnixMilli(highWaterMillis),
	}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	issued := time.UnixMilli(highWaterMillis)
	id, err := mutationreceipt.NewID(retiredEpoch, issued, [24]byte{seed, 1})
	if err != nil {
		t.Fatal(err)
	}
	intent := mutationreceipt.Intent{
		ID:     id,
		Group:  mutationreceipt.GroupID{seed, 2},
		Count:  1,
		Kind:   mutationreceipt.PutVertex,
		Digest: mutationreceipt.IntentDigest([]byte{seed, 3}),
	}
	tx, err := store.Begin(issued)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	classification, _, err := tx.Classify([]mutationreceipt.Intent{intent})
	if err != nil || classification != mutationreceipt.Fresh {
		t.Fatalf("classify retired receipt = %v, %v", classification, err)
	}
	if err := tx.Reserve([][]byte{{seed, 4}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return mutationreceipt.RetiredCatalogSnapshot{
		Version:              1,
		ClockHighWaterMillis: highWaterMillis,
		Epochs: []mutationreceipt.RetiredEpochSnapshot{{
			Policy: mutationreceipt.RetiredEpochPolicy{
				Epoch:      retiredEpoch,
				Retention:  policy.Retention,
				MaxEntries: policy.MaxEntries,
				MaxBytes:   policy.MaxBytes,
			},
			State: state,
		}},
	}, id
}

func captureTestActiveReceipts(runtime *ServingRuntime) (mutationreceipt.Snapshot, error) {
	if runtime.tarp == nil {
		return runtime.receipt.store.Snapshot()
	}
	active, _, view, err := runtime.tarp.captureReceiptState(context.Background(), runtime.receipt)
	if view != nil {
		err = errors.Join(err, view.Close())
	}
	return active, err
}

func observeTestActiveReceipts(runtime *ServingRuntime, ids []mutationreceipt.ID, now time.Time) ([]mutationreceipt.Observation, error) {
	var observations []mutationreceipt.Observation
	err := runtime.Executor().withCommittedView(func() error {
		var err error
		observations, err = runtime.tarp.observeReceiptStatuses(context.Background(), runtime.receipt, ids, now)
		return err
	})
	return observations, err
}

func lookupTestActiveReceipt(runtime *ServingRuntime, id mutationreceipt.ID, now time.Time) (mutationreceipt.Status, mutationreceipt.Receipt, error) {
	observations, err := observeTestActiveReceipts(runtime, []mutationreceipt.ID{id}, now)
	if err != nil {
		return 0, mutationreceipt.Receipt{}, err
	}
	return observations[0].Status, observations[0].Receipt, nil
}

func mustReadDurableRetiredState(t *testing.T, runtime *ServingRuntime) mutationreceipt.RetiredCatalogSnapshot {
	t.Helper()
	var state mutationreceipt.RetiredCatalogSnapshot
	err := runtime.Executor().withExclusiveCommittedView(func() error {
		_, captured, view, err := runtime.tarp.captureReceiptState(t.Context(), runtime.receipt)
		state = captured
		if view != nil {
			err = errors.Join(err, view.Close())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func newEmptyRetiredCatalogSnapshot(
	policy mutationreceipt.Config,
	activeHighWaterMillis int64,
) (mutationreceipt.RetiredCatalogSnapshot, error) {
	slot, err := newEmptyRetiredReceiptCatalogSlot(policy, activeHighWaterMillis)
	if err != nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, err
	}
	return slot.snapshot(policy, activeHighWaterMillis)
}

func graphMutationCommittedFixture(t *testing.T) (*ServingRuntime, *Executor, *graphMutationEnvelope) {
	t.Helper()
	runtime, svc, _ := newActivatedReceiptService(t, 16)
	if _, err := svc.MutateGraph(t.Context(), graphMutationTestRequest(t, runtime, 0x54)); err != nil {
		t.Fatal(err)
	}
	e, ok := mustRetainedPayloads(t, runtime.log)[0].Op.(*graphMutationEnvelope)
	if !ok {
		t.Fatal("wrong envelope")
	}
	return runtime, svc, e
}

// graphMutationEnvelopeFixture supplies accepted wire data, not proof that a
// live mutation committed. Codec and identity tests must not require completing
// production admission within its wall-clock budget merely to obtain input.
func graphMutationEnvelopeFixture(t testing.TB) *graphMutationEnvelope {
	t.Helper()
	issued := time.Unix(1700000000, 0).UTC()
	epoch := mutationreceipt.Epoch{0x42}
	origin := hlc.NodeID{0x31}
	policy := [32]byte{0x23}
	group := mutationreceipt.GroupID{0x54}
	contrib := mutationreceipt.ContribID{1}
	original := []*pb.GraphMutationItem{
		{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: &pb.Vertex{Key: "a", Value: &pb.Vertex_String_{String_: "first"}}}},
		{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: &pb.Vertex{Key: "b", Value: &pb.Vertex_String_{String_: "second"}}}},
		{Operation: &pb.GraphMutationItem_AddEdge{AddEdge: &pb.GraphMutationEdgeAdd{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 2}, ContribId: append([]byte(nil), contrib[:]...)}}},
	}
	call := &pb.ReplicatedGraphMutation{
		Version: 1, DeploymentEpoch: append([]byte(nil), epoch[:]...),
		PolicyFingerprint: append([]byte(nil), policy[:]...),
		Items:             make([]*pb.ReplicatedGraphMutationItem, len(original)),
	}

	for i, item := range original {
		id, err := mutationreceipt.NewID(epoch, issued, [24]byte{0x54, byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		digest, kind, err := graphMutationDigest(item, "")
		if err != nil {
			t.Fatal(err)
		}
		resource, err := graphMutationResource(item, "")
		if err != nil {
			t.Fatal(err)
		}
		receipt := mutationreceipt.Receipt{
			Intent: mutationreceipt.Intent{
				ID: id, Group: group, Index: uint32(i), Count: uint32(len(original)),
				Kind: kind, Digest: digest, Resource: resource,
			},
			Result:         []byte{byte(pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE)},
			DeadlineMillis: issued.Add(time.Hour).UnixMilli(),
		}
		if kind == mutationreceipt.AddEdge {
			receipt.HasContrib, receipt.ContribID = true, contrib
			receipt.Result = binary.BigEndian.AppendUint32(nil, math.Float32bits(2))
		}
		status, err := receiptStatusProto(id, mutationreceipt.Observation{Status: mutationreceipt.Confirmed, Receipt: receipt})
		if err != nil {
			t.Fatal(err)
		}

		call.Items[i] = &pb.ReplicatedGraphMutationItem{Original: item, Receipt: status.GetReceipt(), EdgeAccepted: kind == mutationreceipt.AddEdge}
	}
	for i := 0; i < 2; i++ {
		vertex := proto.Clone(original[i].GetPutVertex()).(*pb.Vertex)
		call.Projection = append(call.Projection, &pb.GraphMutationProjection{ItemIndex: uint32(i), Effect: &pb.GraphMutationProjection_PutVertex{
			PutVertex: &pb.ReplicatedPutVertex{Outcome: &pb.ReplicatedPutVertex_Live{Live: vertex}},
		}})
	}
	call.Projection = append(call.Projection, &pb.GraphMutationProjection{ItemIndex: 2, Effect: &pb.GraphMutationProjection_AddEdge{AddEdge: true}})
	m := &pb.Mutation{
		Origin: append([]byte(nil), origin[:]...), Seq: 1,
		Hlc: prototime.EncodeHLC(hlc.Timestamp{WallNs: issued.Add(time.Second).UnixNano(), NodeID: origin}),
		Op:  &pb.MutationOp{Op: &pb.MutationOp_GraphMutation{GraphMutation: call}},
	}
	e, err := takeGraphMutation(m)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func recoveryGraphPutEffectEntry(t *testing.T, origin byte, wall int64, op *pb.MutationOp) mutationlog.Entry {
	t.Helper()
	m := receiptWALUnionGraphFixture(op)
	m.Origin = bytes.Repeat([]byte{origin}, 16)
	m.Hlc.NodeId = append([]byte(nil), m.Origin...)
	m.Hlc.WallNs = wall
	m.Seq = 1
	effect, err := newGraphPutEffectEnvelope(m, []graphcache.PutOutcome{graphcache.PutOutcomeAppliedAndLive})
	if err != nil {
		t.Fatal(err)
	}
	return mutationlog.Entry{HLC: receiptWALUnionGraphHLC(m), Op: effect}
}

type snapshotFrameSink struct{ frames []*pb.SnapshotResponse }

func (s *snapshotFrameSink) Send(frame *pb.SnapshotResponse) error {
	s.frames = append(s.frames, frame)
	return nil
}

func requireCertifiedVertexDeadlines(t *testing.T, runtime *ServingRuntime) graphstore.VertexTombstoneWitness {
	t.Helper()
	var witness graphstore.VertexTombstoneWitness
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if _, certified, err := view.Rows().OldestVertexTombstoneDeadline(t.Context()); err != nil || !certified {
			t.Fatalf("generation %d deadline certification = %t/%v", view.Generation, certified, err)
		}
		var err error
		witness, err = view.VertexTombstoneWitness(t.Context())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := runtime.graph.AppliedVertexTombstoneWitness(); got != witness || !got.Certified() {
		t.Fatalf("applied D4 witness disagrees with active generation: %+v, want %+v", got, witness)
	}
	return witness
}

// Read the authenticated point on namespaced serving fixtures and keep
// corruption or an unreadable cut distinct from a certified absent Origin.
func requireCommittedOriginSequence(t *testing.T, executor *Executor, origin hlc.NodeID) uint64 {
	t.Helper()
	seq, err := executor.CommittedOriginSequence(t.Context(), origin)
	if err != nil {
		t.Fatalf("committed Origin sequence for %x: %v", origin, err)
	}
	return seq
}

// Reject and repair the original protected owners through native GraphOnly
// publication. The second Add connects a finite omitted Vertex without
// publishing a replacement Vertex row or materializing a cold descriptor.
func repairProtectedAddsConnectingFiniteTestVertex(t *testing.T, runtime *ServingRuntime, executor *Executor, original *pb.Vertex) (graphstore.EdgeKey[string], graphstore.SourceID, hlc.Timestamp) {
	t.Helper()
	second := holdProtectedAddConnectingFiniteTestVertex(t, runtime, executor, original)
	if err := executor.ApplyMutation(t.Context(), second); err != nil {
		t.Fatalf("repair protected Add: %v", err)
	}
	add := second.GetOp().GetAddEdge()
	edge := graphstore.EdgeKey[string]{Tail: add.GetEdge().GetTail(), Head: add.GetEdge().GetHead()}
	for _, vertex := range runtime.graph.SnapshotVertices() {
		if vertex.Key == edge.Tail {
			t.Fatal("repair promoted the finite endpoint descriptor")
		}
	}
	return edge, graphstore.SourceID{ContribID: graphcache.ContribID(add.GetContribId())}, hlcFromProto(second.GetHlc())
}

func holdProtectedAddConnectingFiniteTestVertex(t *testing.T, runtime *ServingRuntime, executor *Executor, original *pb.Vertex) *pb.Mutation {
	t.Helper()
	ctx := t.Context()
	if !runtime.graph.UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("fixture did not elect settled topology")
	}
	if _, err := executor.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{original}}); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.Public().PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{{Tail: "head", Head: "head", Weight: 1}}}); err != nil {
		t.Fatal(err)
	}
	anchor := graphstore.EdgeKey[string]{Tail: "data:head", Head: "data:head"}
	edge := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + original.GetKey(), Head: "data:head"}
	at := runtime.clock.Now().WallNs + 1
	protectedAdd := func(key graphstore.EdgeKey[string], id graphcache.ContribID, origin hlc.NodeID, stamp int64) *pb.Mutation {
		return &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(stamp, origin), NamespaceFormat: keyspace.Version,
			Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
				Edge: &pb.Edge{Tail: key.Tail, Head: key.Head, Weight: 3}, ContribId: id[:],
			}}},
		}
	}
	id := graphcache.ContribID{4}
	first := protectedAdd(anchor, graphcache.ContribID{3}, hlc.NodeID{0xa1}, at)
	second := protectedAdd(edge, id, hlc.NodeID{0xa2}, at+1)
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject protected Add WAL")}
	for i, op := range []*pb.Mutation{first, second} {
		want := []graphcache.EdgeAddOutcome{{Accepted: true, Effective: float32(4 - i)}}
		restore := rejectStoredAddStage(t, runtime, want, refusal)
		err := retainPeerGraphOriginalForTest(t, executor, op)
		restore()
		origin := hlcFromProto(op.GetHlc()).NodeID
		pending := executor.pendingMutations[origin][1]
		if !errors.Is(err, refusal) || pending == nil || !pending.applied || requireCommittedOriginSequence(t, executor, origin) != 0 {
			t.Fatalf("protected original %d did not remain accepted and unpublished: %v", i, err)
		}
	}
	if err := executor.ApplyMutation(ctx, first); err != nil {
		t.Fatalf("repair protected Add: %v", err)
	}
	return second
}

// Missing service rows force ordinary-count fallback and a run flush.
// The coalesced storage effect and original accepted graph envelope are unchanged.
func forceGraphRowRunForTest(rt *ServingRuntime) func() {
	stage := rt.tarp.stage
	rt.tarp.stage = func(ctx context.Context, generation uint64, snap *tarp.Snapshot, out graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if err := stage(ctx, generation, snap, out, keys, writer); err != nil {
			return err
		}
		// Sequence zero with a suffix cannot be a retained relay entry.
		missing := append(tarpEntryKey(generation, 0), 0)
		for range tarp.MaxWriteBatchEntries {
			out.Delete(missing)
		}
		missing = append(missing, make([]byte, 2048)...)
		for i := range uint32(2200) {
			binary.BigEndian.PutUint32(missing[len(missing)-4:], i)
			out.Delete(missing)
		}
		return nil
	}
	return func() { rt.tarp.stage = stage }
}

func (r *tarpRelay) observeReceiptStatuses(ctx context.Context, runtime *receiptServingRuntime, ids []mutationreceipt.ID, now time.Time) ([]mutationreceipt.Observation, error) {
	observations := make([]mutationreceipt.Observation, len(ids))
	err := r.visitReceiptStatuses(ctx, runtime, ids, now, false, func(i int, observation mutationreceipt.Observation, _ [sha256.Size]byte) {
		observations[i] = observation
	})
	if err != nil {
		return nil, err
	}
	return observations, nil
}

func sourceRetirementInputLimitForTest() error {
	return &tarp.OpError{Operation: "apply staged", Phase: "input", Outcome: tarp.NotApplied, Err: errors.Join(
		graphstore.ErrSourceRetirementStagedLimit,
		&tarp.BatchLimitError{Kind: tarp.BatchInputCountLimit, Limit: tarp.MaxStagedApplyEntries, Actual: tarp.MaxStagedApplyEntries + 1},
	)}
}
