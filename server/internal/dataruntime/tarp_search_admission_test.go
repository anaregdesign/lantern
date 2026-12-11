package dataruntime

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/tarp"
)

func TestTarpSearchAdmissionUsesStagedGraphTimeAndDoesNotPublishRejectedRows(t *testing.T) {
	ctx := t.Context()
	authority, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	stage, err := RestoreGraphStorage(ctx, graph, authority)
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	runtime, err := NewTarpGraphServingRuntime(ctx, graph, authority, mutationlog.Options{Capacity: 16}, stage, "")
	if err != nil {
		_ = authority.Close()
		t.Fatal(err)
	}
	defer func() { _ = runtime.Close() }()
	r := runtime.tarp
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "project/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
		options: []search.IndexOption{search.WithAnalysisLimits(search.SearchAnalysisLimits{MaxLiveTerms: 1})},
	}
	if _, err := r.openDiskSearch(ctx, derived, config); err != nil {
		t.Fatal(err)
	}
	r.diskAdmission = true
	write := func(seq uint64, key, text string, expiry time.Time) error {
		t.Helper()
		node := r.db.NodeID()
		clock := r.clock.Now()
		vertex := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: text}}
		tx, err := runtime.graph.BeginVertexPut([]graphcache.VertexItem[string, *pb.Vertex]{
			{Key: key, Value: vertex, Expiration: expiry},
		}, clock, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		entry := mutationlog.Entry{Seq: seq, HLC: clock, Op: &pb.Mutation{
			Seq: seq, Origin: node[:], Hlc: prototime.EncodeHLC(clock),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{vertex}}}},
		}}
		var acknowledged tarpAcknowledgedOrigins
		if _, err := r.writeWithApplyWindow(entry, tx, nil, &acknowledged, 0, nil); err != nil {
			return err
		}
		tx.Commit()
		r.acknowledgedOrigins.Store(&acknowledged)
		return nil
	}
	if err := write(1, "first", "alpha", time.Time{}); err != nil {
		t.Fatal(err)
	}
	before, err := r.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = before.Close() }()
	// The worker may hold its reader gate while it validates a future Graph
	// selector. Admission under the Graph mutation lock must still finish.
	r.diskSearch.mu.Lock()
	err = write(2, "second", "beta", time.Time{})
	r.diskSearch.mu.Unlock()
	var definite *mutationlog.DefiniteWALAbort
	var limit *search.AnalysisLimitError
	if !errors.As(err, &definite) || !errors.As(err, &limit) || limit.Kind != search.LimitLiveTerms || limit.Got != 2 {
		t.Fatalf("staged rejection did not preserve its typed reason: %v", err)
	}
	after, err := r.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = after.Close() }()
	if after.Revision != before.Revision || after.Generation != before.Generation {
		t.Fatal("rejected admission committed a Graph revision")
	}
	if cut, err := readTarpSearchCut(ctx, after.Snapshot, after.Generation); err != nil || cut.last != 1 {
		t.Fatalf("rejected admission changed the Search journal: %+v, %v", cut, err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := rows.GetVertex(after.Snapshot, after.Generation, "second"); err != nil || found {
		t.Fatalf("rejected Vertex reached Tarp: %v %v", found, err)
	}
	if _, found := runtime.graph.GetVertex("second"); found {
		t.Fatal("rejected Vertex escaped staged rollback")
	}
	if err := write(2, "second", "beta", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("born-expired postimage consumed live budget: %v", err)
	}
	if err := write(3, "first", "beta", time.Time{}); err != nil {
		t.Fatalf("replacing the only live term did not free its previous capacity: %v", err)
	}
}

func TestTarpSearchAdmissionWorkspaceGuardsBothPostimages(t *testing.T) {
	ctx := t.Context()
	rt, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	graph := rt.GraphStore()
	public := executor.Public()
	put := func(vertex *pb.Vertex) {
		t.Helper()
		if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
			t.Fatal(err)
		}
	}
	physical := func(key string) string {
		t.Helper()
		encoded, err := keyspace.LogicalKey(key).Encode()
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	put(&pb.Vertex{Key: "base", Value: &pb.Vertex_String_{String_: "old phrase"}})
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	var projected []string
	if _, err := rt.tarp.openDiskSearch(ctx, derived, tarpSearchStartup{
		corpus: "docs", fingerprint: "mutation-workspace/v1",
		analyzer: search.NewScriptAwareAnalyzer(), maxChangeBytes: searchJournalMaxBytes, maxChangeKeys: searchJournalMaxKeys,
		options: []search.IndexOption{search.WithPositions(), search.WithAnalysisLimits(search.SearchAnalysisLimits{MaxDocumentBytes: 64, MaxLiveTerms: 20})},
		project: func(key string, v *pb.Vertex) search.Document {
			projected = append(projected, key)
			if len(v.GetBytes()) != 0 {
				return search.Text("wide phrase")
			}
			return search.Text(v.GetString_())
		},
	}); err != nil {
		t.Fatal(err)
	}
	rt.tarp.diskAdmission = true
	reader := rt.tarp.diskSearch
	index := reader.base.Load()
	pin, err := index.PinAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	old, err := graph.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	wide := make([]byte, 160<<10)
	wide[0] = 0xff
	put(&pb.Vertex{Key: "current", Value: &pb.Vertex_Bytes{Bytes: wide}})
	proposed := &pb.Vertex{Key: "proposed", Value: &pb.Vertex_Bytes{Bytes: wide}, Expiration: timestamppb.New(time.Now().Add(time.Hour))}
	proposedKey, currentKey := physical(proposed.GetKey()), physical("current")
	postimage := &pb.Vertex{Key: proposedKey, Value: proposed.Value, Expiration: proposed.Expiration}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	type witness struct {
		revision uint64
		ref      tarpSearchBaseRef
		cut      tarpSearchCut
		relay    tarpRelayCut
	}
	capture := func() (out witness) {
		t.Helper()
		err := graph.WithReadView(func(view *graphstore.ReadView) error {
			out.revision = view.Revision
			var refErr, searchErr, relayErr error
			out.ref, refErr = readTarpSearchBaseRef(ctx, view)
			out.cut, searchErr = readTarpSearchCut(ctx, view.Snapshot, view.Generation)
			out.relay, relayErr = rt.tarp.readCut(view.Snapshot, view.Generation)
			return errors.Join(refErr, searchErr, relayErr)
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before, commits := capture(), derived.Stats().WriteCommits
	at := time.Now()
	try := func(limit uint64) (refused uint64, err error) {
		t.Helper()
		projected = nil
		release, err := reader.holdAdmission(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		unexpected := errors.New("validation did not refuse this staged postimage")
		err = graph.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
			return stageTarpGraphSearchChanges(ctx, gen, snap, batch, before.relay.digest, [32]byte{}, func(writer graphstore.Writer) error {
				return rows.PutVertex(writer, gen, proposedKey, graphstore.Vertex[*pb.Vertex]{Value: postimage, Expiration: proposed.Expiration.AsTime()})
			}, func(cut tarpSearchCut, proposal searchPostimages) error {
				err := reader.validateAdmissionWithWorkspace(ctx, index, pin, snap, gen, cut, at, proposal, func(total uint64) error {
					if total > limit {
						refused = total
						return &search.BudgetExceededError{Kind: search.WorkDiskReadBytes, Limit: int64(limit)}
					}
					return nil
				})
				if err == nil {
					return unexpected
				}
				return err
			})
		})
		return refused, err
	}
	// Either projected row fits alongside the stored proposal. The two
	// projected Vertices and the encoded proposal cannot all fit together.
	const low = 704 << 10
	refused, err := try(low)
	var definite *mutationlog.DefiniteWALAbort
	if refused <= low || !errors.As(err, &definite) || !slices.Equal(projected, []string{currentKey}) {
		t.Fatalf("admission did not refuse before the proposed projection: bytes=%d projected=%v err=%v", refused, projected, err)
	}
	wire := diskSearchWriteRejection(err)
	if connect.CodeOf(wire) != connect.CodeResourceExhausted ||
		searchErrorDetail(t, wire).GetReason() != pb.SearchErrorReason_SEARCH_WORK_BUDGET_EXHAUSTED {
		t.Fatalf("workspace refusal did not retain the mutation work detail: %v", wire)
	}
	if after := capture(); after != before || reader.base.Load() != index || derived.Stats().WriteCommits != commits ||
		graph.StorageObservation().GraphReadViews != 1 || len(reader.admissionSlot) != 0 {
		t.Fatalf("refusal changed the Graph/Origin/selector or kept its slot or pin: before=%+v after=%+v", before, after)
	}
	if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, proposedKey); err != nil || found {
		t.Fatalf("old Graph pin changed: found=%t err=%v", found, err)
	}
	if err := pin.Validate(ctx, at, nil, nil, search.Budget{}); err != nil {
		t.Fatalf("old derived pin was no longer readable: %v", err)
	}
	put(proposed)
	after := capture()
	stored, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: proposed.GetKey()})
	if err != nil || !proto.Equal(stored.GetVertex(), proposed) || after.cut.last != before.cut.last+1 ||
		after.relay.last != before.relay.last+1 || after.ref != before.ref {
		t.Fatalf("retry did not publish the same proposed row exactly once: cut=%+v err=%v", after, err)
	}

	if err := graph.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		key := tarpSearchChangeKey(gen, after.cut.last, 1)
		chunk, err := snap.GetContext(ctx, key)
		if err != nil {
			return err
		}
		chunk[len(chunk)-1] ^= 1
		batch.Put(key, chunk)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refused, err = try(1)
	if refused <= 1 || !errors.Is(err, search.ErrIndexIncomplete) || errors.Is(err, search.ErrBudgetExceeded) || len(projected) != 0 {
		t.Fatalf("borrower pressure masked invalid committed journal proof: quotes=%d projected=%v err=%v", refused, projected, err)
	}
}

func TestTarpSearchAdmissionPreservesReceiptPutRejectionAndRetry(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	graphDir, searchDir := filepath.Join(root, "graph"), filepath.Join(root, "search")
	cfg := durableRuntimeTestConfig("")
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	plan := tarpSearchStartup{
		corpus: "test", fingerprint: "project/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
		options: []search.IndexOption{search.WithAnalysisLimits(search.SearchAnalysisLimits{MaxLiveTerms: 1})},
	}
	runtime, executor := openTarpReceiptTestRuntime(t, graphDir, cfg, true)
	derived, err := tarpstorage.OpenSearch(context.Background(), searchDir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = derived.Close() })
	id, err := runtime.tarp.openDiskSearch(ctx, derived, plan)
	if err != nil {
		t.Fatal(err)
	}
	runtime.tarp.diskAdmission = true

	request := func(seed byte, key, text string) *pb.PutVerticesRequest {
		return &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: key, Value: &pb.Vertex_String_{String_: text}}},
			ReceiptContext: publicReceiptContext(t, runtime, seed, 1),
		}
	}
	if _, err := executor.PutVertices(ctx, request(0x21, "first", "alpha")); err != nil {
		t.Fatal(err)
	}
	witness := func() (cut tarpSearchCut, durable TarpBackupWitness, revision uint64) {
		t.Helper()
		view, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = view.Close() }()
		cut, err = readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil {
			t.Fatal(err)
		}
		durable, err = runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil {
			t.Fatal(err)
		}
		return cut, durable, view.Revision
	}
	cut, durable, revision := witness()
	proposed := request(0x31, "second", "beta")
	proposed.IfAbsent = true
	result, err := executor.PutVertices(ctx, proposed)
	if result != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("receipt Put admission = %v, %v", result, err)
	}
	detail := searchErrorDetail(t, err)
	if detail.GetReason() != pb.SearchErrorReason_SEARCH_INDEX_BUDGET_EXHAUSTED ||
		detail.GetWorkKind() != string(search.LimitLiveTerms) {
		t.Fatalf("receipt Put lost the exact capacity failure: %v", detail)
	}
	cutAfter, durableAfter, revisionAfter := witness()
	wantRevision := revision
	if durableAfter.ReceiptHighWaterMillis != durable.ReceiptHighWaterMillis {
		// Receipt admission advances its durable monotone clock independently
		// of whether the attempted mutation eventually commits or aborts.
		if durableAfter.ReceiptHighWaterMillis < durable.ReceiptHighWaterMillis {
			t.Fatal("rejection moved the receipt clock backwards")
		}
		wantRevision++
		durableAfter.ReceiptHighWaterMillis = durable.ReceiptHighWaterMillis
	}
	if cutAfter != cut || durableAfter != durable || revisionAfter != wantRevision ||
		executor.LocalSeq(cfg.NodeID) != 1 || executor.receiptCommitFaulted {
		t.Fatal("definite Search abort changed graph, relay, or receipt data")
	}
	if _, live := runtime.graph.GetVertex("second"); live {
		t.Fatal("deferred Search rejection escaped graph rollback")
	}
	status, err := executor.GetReceiptStatuses(ctx, &pb.GetReceiptStatusesRequest{OperationIds: proposed.ReceiptContext.OperationIds})
	if err != nil || len(status.GetStatuses()) != 1 || status.GetStatuses()[0].GetReceipt() != nil {
		t.Fatalf("rejected receipt became durable: %v, %v", status, err)
	}
	// Replace the only live term to release capacity. Reuse the exact request
	// and operation ID that were previously rejected.
	if _, err := executor.PutVertices(ctx, request(0x41, "first", "beta")); err != nil {
		t.Fatal(err)
	}
	beforeRetry, beforeRelay, _ := witness()
	accepted, err := executor.PutVertices(ctx, proposed)
	if err != nil || len(accepted.GetOutcomes()) != 1 || accepted.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("retry = %v, %v", accepted, err)
	}
	var acceptedCut tarpSearchCut
	var acceptedRelay TarpBackupWitness
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		var err error
		acceptedCut, err = readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		acceptedRelay, err = runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		if acceptedRelay.LocalSeq != beforeRelay.LocalSeq+1 || acceptedRelay.ReceiptCount != beforeRelay.ReceiptCount+1 {
			t.Fatalf("Receipt retry did not advance the durable relay and ledger once: %v", acceptedRelay)
		}
		rows, err := diskRows()
		if err != nil {
			return err
		}
		row, found, err := rows.GetVertex(view.Snapshot, view.Generation, "second")
		if err != nil || !found || !proto.Equal(row.Value, proposed.GetVertices()[0]) {
			t.Fatalf("Receipt journal cut lost the accepted Vertex: %v, %t, %v", row.Value, found, err)
		}
		checkSearchJournalPublications(t, view, beforeRetry, acceptedCut,
			searchJournalPublication{digest: acceptedRelay.Digest, keys: []string{"second"}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if err := derived.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, executor = openTarpReceiptTestRuntime(t, graphDir, cfg, false)
	derived, err = tarpstorage.OpenExistingSearch(ctx, searchDir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := runtime.tarp.openDiskSearch(ctx, derived, plan)
	if err != nil || reopened != id {
		t.Fatalf("could not reopen the graph-selected Search base: %d, %v", reopened, err)
	}
	runtime.tarp.diskAdmission = true
	repeated, err := executor.PutVertices(ctx, proposed)
	if err != nil || !proto.Equal(accepted, repeated) || executor.LocalSeq(cfg.NodeID) != 3 {
		t.Fatalf("reopen changed receipt retry: %v, %v", repeated, err)
	}
	repeatedCut, repeatedRelay, _ := witness()
	if repeatedRelay.ReceiptHighWaterMillis < acceptedRelay.ReceiptHighWaterMillis {
		t.Fatal("Receipt replay after reopen decreased the durable high-water")
	}
	repeatedRelay.ReceiptHighWaterMillis = acceptedRelay.ReceiptHighWaterMillis
	if repeatedCut != acceptedCut || repeatedRelay != acceptedRelay {
		t.Fatal("Receipt replay after reopen advanced Search or changed the original durable relay and receipt cut")
	}
	blocked := request(0x51, "second", "gamma")
	blocked.IfAbsent = true
	notApplied, err := executor.PutVertices(ctx, blocked)
	if err != nil || !slices.Equal(notApplied.GetOutcomes(), []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET}) {
		t.Fatalf("all-skipped Receipt Put = %v, %v", notApplied, err)
	}
	blockedCut, blockedRelay, _ := witness()
	if blockedCut != acceptedCut || blockedRelay.LocalSeq != acceptedRelay.LocalSeq+1 || blockedRelay.ReceiptCount != acceptedRelay.ReceiptCount+1 {
		t.Fatal("all-skipped Receipt did not publish its outcome without a Search change")
	}
	vertex, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "second"})
	if err != nil || vertex.GetVertex().GetString_() != "beta" {
		t.Fatalf("reopen lost the accepted Vertex: %v, %v", vertex, err)
	}
	// A local search budget cannot invalidate a peer's already accepted Graph
	// effect. The graph converges and Search reports its exact over-limit state.
	peer := hlc.NodeID{0x45}
	stamp := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: peer}
	if err := executor.ApplyMutation(ctx, &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: "peer", Value: &pb.Vertex_String_{String_: "gamma"}},
		}}},
	}); err != nil {
		t.Fatalf("local Search admission rejected a committed peer effect: %v", err)
	}
	if got, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "peer"}); err != nil || got.GetVertex().GetString_() != "gamma" {
		t.Fatalf("peer effect did not reach Graph: %v, %v", got, err)
	}
	captured, err := (searchReader{service: executor}).Capture(ctx, query.Spec{Query: "beta", Limit: 5})
	if err != nil || !errors.Is(captured.BackendError, search.ErrIndexIncomplete) || len(captured.Hits) != 0 {
		t.Fatalf("over-budget peer cut emitted Search results: %+v, %v", captured, err)
	}

}

type searchJournalPublication struct {
	digest [32]byte
	keys   []string
}

func TestTarpSearchJournalsStagedImplicitPutEndpointsDuringSidecarOutage(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = derived.Close() })
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "implicit-put/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	if _, err := runtime.tarp.openDiskSearch(ctx, derived, config); err != nil {
		t.Fatal(err)
	}
	runtime.tarp.diskAdmission = true
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	before, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := derived.Close(); err != nil {
		t.Fatal(err)
	}
	writer := runtime.tarp.stage
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snapshot *tarp.Snapshot, batch graphstore.Writer,
		keys graphcache.StorageKeys[string], staged graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if _, ok := staged.(*graphcache.EdgeResetTransaction[string, *pb.Vertex]); !ok {
			return errors.New("ordinary Edge Put did not stage endpoint postimages")
		}
		return writer(ctx, gen, snapshot, batch, keys, staged)
	}
	defer func() { runtime.tarp.stage = writer }()
	expiresAt := timestamppb.New(time.Now().Add(45 * time.Minute))
	public := executor.Public()
	got, err := public.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: "a", Head: "b", Weight: 3, Expiration: expiresAt},
		{Tail: "a", Head: "b", Weight: 4, Expiration: timestamppb.New(time.Unix(1, 0))},
	}})
	want := []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_EXPIRED}
	if err != nil || !slices.Equal(got.GetOutcomes(), want) {
		t.Fatalf("staged ordered Put = %v, %v", got, err)
	}
	if result, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "a", Head: "b"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("accepted barrier left an Edge = %v, %v", result, err)
	}
	for _, key := range []string{"a", "b"} {
		result, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || result.GetVertex().GetKey() != key {
			t.Fatalf("first live Put's Vertex %q = %v, %v", key, result, err)
		}
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		after, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		witness, err := runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil || witness.LocalSeq != 1 {
			t.Fatalf("ordered Put relay = %+v, %v", witness, err)
		}
		rows, err := diskRows()
		if err != nil {
			return err
		}
		for _, key := range []string{"data:a", "data:b"} {
			row, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || !found || !row.Expiration.Equal(expiresAt.AsTime()) {
				t.Fatalf("first live Put's selected Vertex %q = %+v, %t, %v", key, row, found, err)
			}
		}
		checkSearchJournalPublications(t, view, before, after, searchJournalPublication{digest: witness.Digest, keys: []string{"data:a", "data:b"}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if cut, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation); err != nil || cut != before {
		t.Fatalf("old pin changed its Search journal = %+v, %v", cut, err)
	}
}

func checkSearchJournalPublications(t *testing.T, view *graphstore.ReadView, before, after tarpSearchCut, want ...searchJournalPublication) {
	t.Helper()
	ctx := t.Context()
	if after.last != before.last+uint64(len(want)) {
		t.Fatalf("Search journal advanced from %d to %d, want %d new publications", before.last, after.last, len(want))
	}
	changed := make([][]string, len(want))
	if err := visitTarpSearchChanges(ctx, view.Snapshot, view.Generation, after, before.last, before.digest,
		searchJournalMaxBytes, searchJournalMaxKeys, func(seq uint64, key string) error {
			changed[seq-before.last-1] = append(changed[seq-before.last-1], key)
			return nil
		}); err != nil {
		t.Fatal(err)
	}
	for i, publication := range want {
		seq := before.last + uint64(i) + 1
		footer, err := readTarpSearchChangeFooter(ctx, view.Snapshot, view.Generation, seq)
		if err != nil || footer.publication != publication.digest || !slices.Equal(changed[i], publication.keys) {
			t.Fatalf("Search publication %d = %x, %v, %v, want relay digest %x and keys %v",
				seq, footer.publication, changed[i], err, publication.digest, publication.keys)
		}
	}
}

func TestTarpSearchAdmissionWaitsForTheSelectedRefreshBeforeStaging(t *testing.T) {
	ctx := t.Context()
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graphDB, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	stage, err := RestoreGraphStorage(ctx, graph, graphDB)
	if err != nil {
		_ = graphDB.Close()
		t.Fatal(err)
	}
	runtime, err := NewTarpGraphServingRuntime(ctx, graph, graphDB, mutationlog.Options{Capacity: 16}, stage, "")
	if err != nil {
		_ = graphDB.Close()
		t.Fatal(err)
	}
	defer func() { _ = runtime.Close() }()
	executor := runtime.Executor()
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "admission-race/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	relay := runtime.tarp
	if _, err := relay.openDiskSearch(ctx, derived, config); err != nil {
		t.Fatal(err)
	}
	relay.diskAdmission = true
	put := func(ctx context.Context, key string) error {
		_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}},
		})
		return err
	}
	if err := put(ctx, "initial"); err != nil {
		t.Fatal(err)
	}
	reader := relay.diskSearch
	reader.commitGraph = executor.commitTarpSearchGraphRows
	base := reader.base.Load()

	// Retain the Graph writer gate while refresh commits the newer footer
	// in the sidecar. Its Graph selector and handle remain at the old cut.
	writerEntered := make(chan struct{})
	writerRelease := make(chan struct{})
	releaseWriter := sync.OnceFunc(func() { close(writerRelease) })
	defer releaseWriter()
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- relay.db.Update(func(uint64, *tarp.Snapshot, *tarp.WriteBatch) error {
			close(writerEntered)
			<-writerRelease
			return nil
		})
	}()
	select {
	case <-writerEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("Graph writer did not enter")
	}
	refreshDone := make(chan error, 1)
	go func() {
		_, _, err := reader.advance(ctx, relay.db, derived, base.BaseID(), config.analyzer, nil, search.Budget{})
		refreshDone <- err
	}()
	awaitSearchRefresh(t, func() bool {
		_, err := search.OpenDiskIndex(ctx, derived, base.BaseID(), base.Source(), config.analyzer, nil)
		return errors.Is(err, search.ErrDiskIndex)
	})
	if reader.base.Load() != base {
		t.Fatal("refresh advanced the handle before selecting it in Graph")
	}

	startPut := func(key string) (context.CancelFunc, <-chan error) {
		t.Helper()
		putCtx, cancel := context.WithCancel(ctx)
		observed := &searchAdmissionObservedContext{Context: putCtx, waiting: make(chan struct{})}
		done := make(chan error, 1)
		go func() { done <- put(observed, key) }()
		select {
		case <-observed.waiting:
		case err := <-done:
			cancel()
			t.Fatalf("Put returned before waiting for the incomplete refresh: %v", err)
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("Put staged without waiting for Search admission")
		}
		return cancel, done
	}
	cancel, canceled := startPut("canceled")
	cancel()
	select {
	case err := <-canceled:
		if connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatalf("waiting Put returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting Put did not honor cancellation")
	}

	cancel, accepted := startPut("accepted")
	defer cancel()
	releaseWriter()
	select {
	case err := <-writerDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Graph writer did not release")
	}
	select {
	case err := <-refreshDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not select its footer")
	}
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatalf("Put rejected a healthy selected refresh: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Put did not resume after refresh")
	}
	if seq := executor.LocalSeq(runtime.NodeID()); seq != 2 {
		t.Fatalf("canceled admission changed the origin sequence: %d", seq)
	}
	if _, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "canceled"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("canceled admission reached the Graph: %v", err)
	}
}
