package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestVertexReadsTransferIndependentBytes(t *testing.T) {
	for _, backend := range []struct {
		name string
		open func(*testing.T) *Executor
	}{
		{"RAM", func(t *testing.T) *Executor {
			graph := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			graphcache.EnableStorageKeyPrefixIndex(graph)
			return NewExecutor(graph)
		}},
		{"Tarp", func(t *testing.T) *Executor {
			_, executor := openStoredPrefixRuntime(t, t.TempDir())
			return executor
		}},
	} {
		t.Run(backend.name, func(t *testing.T) {
			ctx := t.Context()
			executor := backend.open(t)
			const key = "bytes:vertex"
			want := []byte("value")
			if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: bytes.Clone(want)}},
			}); err != nil {
				t.Fatal(err)
			}
			batch, err := executor.GetVertices(ctx, &pb.GetVerticesRequest{Keys: []string{key, key}})
			if err != nil || len(batch.GetVertices()) != 2 || !bytes.Equal(batch.GetVertices()[0].GetBytes(), want) {
				t.Fatalf("duplicate read: %v, %v", batch, err)
			}
			batch.GetVertices()[0].GetBytes()[0] = 0
			if !bytes.Equal(batch.GetVertices()[1].GetBytes(), want) {
				t.Fatal("duplicate request positions shared a Vertex value")
			}
			page, err := executor.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "bytes:"})
			if err != nil || len(page.GetVertices()) != 1 || !bytes.Equal(page.GetVertices()[0].GetBytes(), want) {
				t.Fatalf("scan did not see the committed Vertex: %v, %v", page, err)
			}
			page.GetVertices()[0].GetBytes()[0] = 0
			followUp, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
			if err != nil || !bytes.Equal(followUp.GetVertex().GetBytes(), want) {
				t.Fatalf("changing a scan response changed the committed Vertex: %v, %v", followUp, err)
			}
		})
	}
}

func TestStoredQueryPinsFollowPointAndScanCaptures(t *testing.T) {
	ctx := t.Context()
	rt, executor := openStoredPrefixRuntime(t, t.TempDir())
	if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "sample"}, {Key: "destination"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "sample", Head: "destination", Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	db := rt.GraphStore()
	other, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()

	readers := []struct {
		name string
		read func(context.Context) error
	}{
		{"point", func(ctx context.Context) error {
			_, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "sample"})
			return err
		}},
		{"scan", func(ctx context.Context) error {
			_, err := executor.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "sample"})
			return err
		}},
		{"edge scan", func(ctx context.Context) error {
			_, err := executor.ScanEdges(ctx, &pb.ScanEdgesRequest{TailPrefix: "sample"})
			return err
		}},
	}
	for _, reader := range readers {
		t.Run(reader.name, func(t *testing.T) {
			refused := connect.NewError(connect.CodeResourceExhausted, errors.New("response credit refused"))
			for _, want := range []error{nil, refused} {
				observed := false
				admitted := requestbudget.WithResponseMaterialization(ctx, func(uint64) error {
					pins := db.StorageObservation()
					switch pins.GraphQueryReadViews {
					case 0:
						if pins.GraphReadViews != 1 {
							t.Fatalf("ordinary query pin was attributed to a different owner: %+v", pins)
						}
						return nil
					case 1:
						if pins.GraphReadViews != 2 || pins.GraphRetiredQueryReadViews != 0 {
							t.Fatalf("point or scan borrowed an unexpected cut: %+v", pins)
						}
						observed = true
						return want
					default:
						t.Fatalf("unexpected number of ordinary query pins: %+v", pins)
						return nil
					}
				})
				if err := reader.read(admitted); !errors.Is(err, want) || !observed {
					t.Fatalf("query result = %v (observed query pin %t), want %v", err, observed, want)
				}
				if pins := db.StorageObservation(); pins.GraphReadViews != 1 || pins.GraphQueryReadViews != 0 {
					t.Fatalf("finished query retained a pin or released another owner: %+v", pins)
				}
			}
		})
	}
}

func TestGraphOnlyPointReadUsesInheritedApplyCut(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rt, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	vertex := func(value string) *pb.Vertex {
		return &pb.Vertex{Key: "key", Value: &pb.Vertex_String_{String_: value}}
	}
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex("before")}); err != nil {
		t.Fatal(err)
	}
	db := rt.GraphStore()
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	inherited := db.CommittedRevision()
	entered := make(chan *priorGraphReadWindow, 1)
	selected := make(chan struct{})
	allowApply, allowRelease := make(chan struct{}), make(chan struct{})
	var applyOnce, releaseOnce sync.Once
	resumeApply := func() { applyOnce.Do(func() { close(allowApply) }) }
	resumeRelease := func() { releaseOnce.Do(func() { close(allowRelease) }) }
	done := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		defer close(done)
		gate := executor.lockPublicationGate("local_put", false)
		defer gate.Unlock()
		executor.inheritGraphReadCutLocked()
		result <- db.UpdateRowsWithApplyWindow(ctx, func(g uint64, _ *tarp.Snapshot, out graphstore.Writer) error {
			return rows.PutVertex(out, g, "key", graphstore.Vertex[*pb.Vertex]{Value: vertex("after")})
		}, func(g, rev uint64, active bool) {
			if active {
				executor.replicationCutMu.observePriorGraphApply(g, rev, true)
				entered <- executor.replicationCutMu.priorGraphRead.Load()
				<-allowApply
				return
			}
			// Hold the old window past storage selection deliberately. The
			// reader must still refuse a newly selected revision.
			close(selected)
			<-allowRelease
			executor.replicationCutMu.observePriorGraphApply(g, rev, false)
		})
	}()
	defer func() { resumeApply(); resumeRelease(); <-done }()
	var window *priorGraphReadWindow
	select {
	case window = <-entered:
	case <-ctx.Done():
		t.Fatal("writer did not reach ordinary Apply", ctx.Err())
	}
	if window == nil || window.db != db || window.revision != inherited {
		t.Fatalf("writer exposed the wrong inherited cut: %+v", window)
	}
	type readResult struct {
		value   *pb.GetVertexResponse
		err     error
		queried bool
	}
	read := make(chan readResult, 1)
	go func() {
		queried := false
		admitted := requestbudget.WithResponseMaterialization(ctx, func(uint64) error {
			queried = queried || db.StorageObservation().GraphQueryReadViews == 1
			return nil
		})
		v, err := executor.GetVertex(admitted, &pb.GetVertexRequest{Key: "key"})
		read <- readResult{v, err, queried}
	}()
	select {
	case got := <-read:
		if got.err != nil || got.value.GetVertex().GetString_() != "before" || !got.queried {
			t.Fatalf("stopped writer read = %v/%v (observed query pin %t)", got.value, got.err, got.queried)
		}
	case <-ctx.Done():
		t.Fatal("exact stopped writer point read waited for the publication gate", ctx.Err())
	}
	resumeApply()
	select {
	case <-selected:
	case <-ctx.Done():
		t.Fatal("writer did not select the new storage revision", ctx.Err())
	}
	if db.CommittedRevision() != inherited+1 {
		t.Fatalf("GraphStore revision = %d, prior %d", db.CommittedRevision(), inherited)
	}
	executor.snapshotReadCutMu.RLock()
	used, err := executor.capturePriorGraphRowsLocked(ctx, window, 1, func(graphRead) error {
		t.Fatal("reader captured an unacknowledged new revision using the old window")
		return nil
	})
	executor.snapshotReadCutMu.RUnlock()
	if used || err != nil {
		t.Fatalf("new storage revision used old authorization: %v/%v", used, err)
	}
	resumeRelease()
	<-done
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if executor.replicationCutMu.priorGraphRead.Load() != nil {
		t.Fatal("Apply window outlived its publication owner")
	}
	got, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "key"})
	if err != nil || got.GetVertex().GetString_() != "after" {
		t.Fatalf("committed new revision = %v/%v", got, err)
	}
}

func TestGraphOnlyPointReadFencesRejectedApply(t *testing.T) {
	ctx := t.Context()
	rt, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	put := func(value string) error {
		_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: "key", Value: &pb.Vertex_String_{String_: value},
		}})
		return err
	}
	if err := put("before"); err != nil {
		t.Fatal(err)
	}
	db := rt.GraphStore()
	inherited := db.CommittedRevision()
	stage := rt.tarp.stage
	reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("inject rejected Vertex publication")}
	rt.tarp.stage = func(ctx context.Context, g uint64, snap *tarp.Snapshot, out graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if executor.replicationCutMu.priorGraphRead.Load() != nil {
			t.Fatal("preparation published an Apply window")
		}
		if err := stage(ctx, g, snap, out, keys, writer); err != nil {
			return err
		}
		return reject
	}
	if err := put("rejected"); !errors.Is(err, reject) || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("rejected Put = %v", err)
	}
	rt.tarp.stage = stage
	if db.CommittedRevision() != inherited || executor.replicationCutMu.priorGraphRead.Load() != nil {
		t.Fatal("rejected Set changed the selected revision or left a read window")
	}
	if got, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "key"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("point reader bypassed established publication fault: %v/%v", got, err)
	}
	func() {
		gate := executor.lockPublicationGate("local_put", false)
		defer gate.Unlock()
		executor.inheritGraphReadCutLocked()
		executor.replicationCutMu.observePriorGraphApply(1, inherited, true)
		if executor.replicationCutMu.priorGraphRead.Load() != nil {
			t.Fatal("a later owner borrowed the already-faulted cut")
		}
	}()
	if err := put("repaired"); err != nil {
		t.Fatal(err)
	}
	if got, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "key"}); err != nil || got.GetVertex().GetString_() != "repaired" {
		t.Fatalf("ordinary repair did not reopen point read: %v/%v", got, err)
	}
}

func TestStoredIlluminateUsesPriorCutDuringLocalEdgeAdd(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	const seed, first, second, forbidden = "seed", "route:a", "route:b", "route:denied"
	keys := []string{seed, first, second, forbidden}
	var vertices []*pb.Vertex
	for _, key := range keys {
		vertices = append(vertices, &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}})
	}
	if _, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().UTC().Add(time.Hour)
	seedEdges := &pb.PutEdgesRequest{Edges: []*pb.Edge{
		{Tail: seed, Head: first, Weight: 2, Expiration: timestamppb.New(deadline)},
		{Tail: seed, Head: second, Weight: 4, Expiration: timestamppb.New(deadline)},
		{Tail: seed, Head: forbidden, Weight: 64, Expiration: timestamppb.New(deadline)},
	}}
	if _, err := s.PutEdges(ctx, seedEdges); err != nil {
		t.Fatal(err)
	}
	ranges := []graphcache.KeyRange{{Lower: "route:a", Upper: "route:c"}, {Lower: "seed", Upper: "seed\x00"}}
	view, err := graphcache.NewQueryView(ranges, ranges)
	if err != nil {
		t.Fatal(err)
	}
	scoped := graphcache.WithQueryView(ctx, view)
	var reservations []uint64
	scoped = requestbudget.WithResponseMaterialization(scoped, func(bytes uint64) error {
		reservations = append(reservations, bytes)
		return nil
	})
	request := &pb.IlluminateRequest{
		Seed: seed, VertexPrefix: "route:", Weighting: pb.Weighting_WEIGHTING_BM25,
		Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}},
	}
	check := func(resp *pb.IlluminateResponse, err error, head string, weight float64) {
		t.Helper()
		graph := resp.GetGraph()
		edges := graph.GetEdges()
		if err != nil || len(edges) != 1 || edges[0].GetTail() != seed || edges[0].GetHead() != head ||
			!edges[0].GetExpiration().AsTime().Equal(deadline) ||
			edges[0].GetWeight() != float32(search.BM25Score(weight, 3, 1, 1, 3, search.DefaultBM25K1, search.DefaultBM25B)) ||
			len(graph.GetVertices()) != 2 {
			t.Fatalf("stored scoped Illuminate = %v/%v, want %s with weight %g and expiry %v", resp, err, head, weight, deadline)
		}
		for _, vertex := range graph.GetVertices() {
			if vertex.GetKey() != seed && vertex.GetKey() != head || vertex.GetString_() != vertex.GetKey() {
				t.Fatalf("unexpected scoped Vertex: %v", vertex)
			}
		}
	}
	origin := rt.clock.NodeID()
	beforeSeq := s.LocalSeq(origin)
	entered, resume, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	writerResult := make(chan error, 1)
	go func() {
		defer close(finished)
		writerResult <- publishStoppedIlluminateEdgeAdd(ctx, s, &pb.Edge{
			Tail: seed, Head: first, Weight: 4, Expiration: timestamppb.New(deadline),
		}, entered, resume)
	}()
	var resumeOnce sync.Once
	release := func() { resumeOnce.Do(func() { close(resume) }) }
	defer func() { release(); <-finished }()
	select {
	case <-entered:
	case err := <-writerResult:
		t.Fatalf("the exact Edge Add did not reach ordinary Apply: %v", err)
	case <-ctx.Done():
		t.Fatal("the exact Edge Add did not reach ordinary Apply", ctx.Err())
	}
	if window := s.replicationCutMu.priorGraphRead.Load(); window == nil || window.revision != rt.GraphStore().CommittedRevision() {
		t.Fatalf("ordinary Edge Apply did not expose the current inherited cut: %+v", window)
	}
	type walkResult struct {
		response *pb.IlluminateResponse
		err      error
	}
	walked := make(chan walkResult, 1)
	go func() {
		resp, err := s.Illuminate(scoped, request)
		walked <- walkResult{resp, err}
	}()
	select {
	case got := <-walked:
		check(got.response, got.err, second, 4)
		if len(reservations) < 7 {
			t.Fatalf("inherited cut did not reserve the selected adjacency, vertices and Graph assembly: %v", reservations)
		}
	case <-ctx.Done():
		t.Fatal("stored Illuminate waited for the stopped Edge writer", ctx.Err())
	}
	release()
	if err := <-writerResult; err != nil {
		t.Fatal(err)
	}
	if s.LocalSeq(origin) != beforeSeq+1 || s.replicationCutMu.priorGraphRead.Load() != nil {
		t.Fatal("committed Edge Add did not finish its origin or revoke its read window")
	}
	got, err := s.Illuminate(scoped, request)
	check(got, err, first, 6)
}

// Only the Apply observer is different from an ordinary staged Edge append.
// The test keeps the actual Tarp transaction and release ordering intact.
func publishStoppedIlluminateEdgeAdd(ctx context.Context, s *Executor, edge *pb.Edge, entered chan<- struct{}, resume <-chan struct{}) error {
	gate := s.lockPublicationGate("local_add", false)
	defer gate.Unlock()
	s.inheritGraphReadCutLocked()
	if err := s.prepareLocalMutationLocked(); err != nil {
		return err
	}
	graph := s.storedEdgeGraphLocked()
	if graph == nil {
		return errors.New("missing clean stored graph")
	}
	s.receiptOriginCutMu.Lock()
	defer s.receiptOriginCutMu.Unlock()
	ts := s.clock.Now()
	request := &pb.AddEdgesRequest{Edges: []*pb.Edge{edge}}
	mutation := s.newLocalMutationLocked(&pb.MutationOp{Op: &pb.MutationOp_AddEdges{AddEdges: request}}, ts)
	stage, err := graph.TryStoredEdgeAppend(ctx, []graphcache.EdgeItem[string]{
		{Tail: edge.GetTail(), Head: edge.GetHead(), Weight: edge.GetWeight(), Expiration: edge.GetExpiration().AsTime(), ContribID: contribIDFor(mutation.GetOrigin(), mutation.GetSeq(), 0)},
	}, ts, nil)
	if err != nil || stage == nil {
		return errors.Join(errors.New("missing exact stored Edge Add stage"), err)
	}
	defer stage.Abort()
	effect, err := newGraphAddEffectEnvelope(mutation, stage.Result())
	if err != nil {
		return err
	}
	origin, ok := s.origins.stageNext(s.clock.NodeID(), mutation.GetSeq(), ts)
	if !ok {
		return errors.New("could not stage test Edge origin")
	}
	defer origin.Abort()
	window := s.replicationCutMu.priorGraphApplyWindow(s.runtime.GraphStore())
	if window == nil {
		return errors.New("clean Edge Add lacked an inherited cut")
	}
	publication := stagedPublication{service: s, applyWindow: func(gen, rev uint64, active bool) {
		window(gen, rev, active)
		if active {
			close(entered)
			<-resume
		}
	}}
	return publication.commit(effect, ts, nil, stage.Commit, origin, stage)
}

func TestStoredIlluminateKeepsRejectedEdgeAndSnapshotFences(t *testing.T) {
	ctx := t.Context()
	rt, s := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	if _, err := s.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "seed", Head: "head", Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	previous := rt.GraphStore().CommittedRevision()
	origin := rt.clock.NodeID()
	beforeSeq := s.LocalSeq(origin)
	request := &pb.IlluminateRequest{Seed: "seed", Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}}}
	originalStage := rt.tarp.stage
	reject := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("inject rejected Edge Add publication")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if s.replicationCutMu.priorGraphRead.Load() != nil {
			t.Fatal("Edge preparation exposed a read window")
		}
		if _, ok := writer.(*graphcache.EdgeAddTransaction[string, *pb.Vertex]); !ok {
			t.Fatalf("fixture missed the staged Edge Add lane: %T", writer)
		}
		if err := originalStage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return reject
	}
	_, err := s.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "seed", Head: "head", Weight: 1}})
	rt.tarp.stage = originalStage
	if !errors.Is(err, reject) || connect.CodeOf(err) != connect.CodeUnavailable || s.pendingLocalMutation == nil ||
		s.LocalSeq(origin) != beforeSeq || rt.GraphStore().CommittedRevision() != previous || s.replicationCutMu.priorGraphRead.Load() != nil {
		t.Fatalf("rejected Edge Add changed its committed cut: %v", err)
	}
	if got, err := s.Illuminate(ctx, request); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stored Illuminate bypassed the publication fault: %v/%v", got, err)
	}
	func() {
		gate := s.lockPublicationGate("test_edge_repair", false)
		defer gate.Unlock()
		if err := s.prepareLocalMutationLocked(); err != nil {
			t.Fatal(err)
		}
	}()
	got, err := s.Illuminate(ctx, request)
	edges := got.GetGraph().GetEdges()
	if err != nil || len(edges) != 1 || edges[0].GetWeight() != 3 || s.LocalSeq(origin) != beforeSeq+1 {
		t.Fatalf("repaired Edge Add = %v/%v", got, err)
	}
	finish, err := s.BeginSnapshotInstallChecked(ctx, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer finish(false)
	if got, err := s.Illuminate(ctx, request); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stored Illuminate bypassed Snapshot install: %v/%v", got, err)
	}
}

func TestDiskGraphReadRPCs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := graphstore.Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	const nanBits uint32 = 0x7fc12345
	deadline := time.Now().Add(time.Hour).UTC()
	expired := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	storedValue := &pb.Vertex{Key: "b\x00", Expiration: timestamppb.New(deadline)}
	storedValue.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 1})
	storedValue.Expiration.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 2})
	walkValue := &pb.Vertex{Key: "c", Value: &pb.Vertex_Bytes{Bytes: []byte{0x00, 0xff, 0x2a}}}
	if err := db.Update(func(g uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
		for _, key := range []string{"a", "b", "b\x00", "c", "d", "z"} {
			v := graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: key}}
			if key == "d" {
				v.Expiration = expired
				v.Value.Expiration = timestamppb.New(expired)
			}
			if key == "a" {
				v.Value = nil
			}
			if key == storedValue.Key {
				v.Value, v.Expiration = storedValue, deadline
			}
			if key == walkValue.Key {
				v.Value = walkValue
			}
			if err := rows.PutVertex(b, g, key, v); err != nil {
				return err
			}
		}
		for _, head := range []string{"a", "b", "b\x00", "c", "d", "missing", "z"} {
			k := graphstore.EdgeKey[string]{Tail: "a", Head: head}
			if err := rows.PutEdge(b, g, k, graphstore.Edge{LastOrdinal: 2}); err != nil {
				return err
			}
			reset, add := graphstore.Source{Weight: 1}, graphstore.Source{Weight: 3}
			switch head {
			case "b\x00":
				add.Weight = -1
			case "z":
				// A recovered historical weight must keep its float32 payload on reads.
				reset = graphstore.Source{Weight: math.Float32frombits(nanBits), Expiration: deadline}
				add.Expiration = deadline
			}
			if err := rows.ReplaceSource(b, g, k, graphstore.SourceID{}, nil, &reset); err != nil {
				return err
			}
			if err := rows.PutSource(b, g, k, graphstore.SourceID{Ordinal: 1}, add); err != nil {
				return err
			}
			if err := rows.PutSource(b, g, k, graphstore.SourceID{Ordinal: 2}, graphstore.Source{Weight: 100, Expiration: expired}); err != nil {
				return err
			}
		}
		return rows.MarkIncomingEdgeIndex(b, g)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = graphstore.OpenExisting(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewExecutor(nil) // any in-memory fallback would panic
	s.runtime = &ServingRuntime{tarp: &tarpRelay{db: db}}
	const largeScanLimit = 1 << 20
	scanLimits := defaultScanLimits()
	scanLimits.ScanMaxLimit = largeScanLimit
	scanLimits.DeleteByPrefixDefaultLimit, scanLimits.DeleteByPrefixMaxLimit = 3, 3
	s.WithScanLimits(scanLimits)
	if got, err := s.Illuminate(ctx, &pb.IlluminateRequest{
		Seed: "a", Weighting: pb.Weighting_WEIGHTING_BM25,
		Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}},
	}); got != nil || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("durable traversal without certified topology = %v, %v", got, err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	if result, err := s.GetEdges(ctx, &pb.GetEdgesRequest{Edges: []*pb.EdgeKey{{Tail: "a", Head: "a"}}}); result != nil || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("durable edge lookup without certified source order = %v, %v", result, err)
	}
	if result, err := s.Public().DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "a", DryRun: true}); result != nil || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("durable edge dry run without certified source order = %v, %v", result, err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}

	vertices, err := s.GetVertices(ctx, &pb.GetVerticesRequest{Keys: []string{"a", "d", "missing", "a", "b\x00"}})
	if err != nil || len(vertices.GetVertices()) != 3 || !vertices.GetVertices()[0].GetNil() ||
		!proto.Equal(vertices.GetVertices()[2], storedValue) || !slices.Equal(vertices.GetMissing(), []string{"d", "missing"}) {
		t.Fatalf("vertex batch=%v err=%v", vertices, err)
	}
	key := func(head string) *pb.EdgeKey { return &pb.EdgeKey{Tail: "a", Head: head} }
	z := key("z")
	request := []*pb.EdgeKey{z, key("missing"), key("a"), key("b\x00"), z, key("d"), key("absent"), key("missing")}
	edges, err := s.GetEdges(ctx, &pb.GetEdgesRequest{Edges: request})
	recovered := &pb.Edge{Tail: "a", Head: "z", Weight: math.Float32frombits(nanBits), Expiration: timestamppb.New(deadline)}
	wantEdges := &pb.GetEdgesResponse{
		Edges:   []*pb.Edge{recovered, {Tail: "a", Head: "a", Weight: 4}, recovered},
		Missing: []*pb.EdgeKey{key("missing"), key("b\x00"), key("d"), key("absent"), key("missing")},
	}
	if err != nil || !proto.Equal(edges, wantEdges) {
		t.Fatalf("edge batch=%v err=%v, want %v", edges, err, wantEdges)
	}
	// Protobuf equality treats all NaNs as equal. Check each duplicate's bits.
	for _, i := range []int{0, 2} {
		if bits := math.Float32bits(edges.Edges[i].Weight); bits != nanBits {
			t.Fatalf("edge %d weight bits = %08x, want %08x", i, bits, nanBits)
		}
	}
	ranges := []graphcache.KeyRange{{Lower: "a", Upper: "b"}, {Lower: "b\x00", Upper: "e"}}
	view, err := graphcache.NewQueryView(ranges, ranges)
	if err != nil {
		t.Fatal(err)
	}
	scoped := graphcache.WithQueryView(ctx, view)
	t.Run("Edge prefix Delete dry run", func(t *testing.T) {
		revision := db.CommittedRevision()
		for _, tc := range []struct {
			name       string
			ctx        context.Context
			headPrefix string
			limit      uint32
			want       uint64
		}{
			{name: "visible endpoints only", ctx: scoped, want: 2},
			{name: "tail and head prefixes", ctx: scoped, headPrefix: "c", want: 1},
			{name: "expired endpoint", ctx: ctx, headPrefix: "d"},
			{name: "missing endpoint", ctx: ctx, headPrefix: "missing"},
			{name: "zero aggregate", ctx: ctx, headPrefix: "b\x00"},
			{name: "requested limit", ctx: ctx, limit: 1, want: 1},
			{name: "configured maximum", ctx: ctx, limit: largeScanLimit, want: 3},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := s.Public().DeleteEdgesByPrefix(tc.ctx, &pb.DeleteEdgesByPrefixRequest{
					TailPrefix: "a", HeadPrefix: tc.headPrefix, Limit: tc.limit, DryRun: true,
				})
				if err != nil || got.GetDeleted() != tc.want {
					t.Fatalf("dry run = %v, %v, want %d", got, err, tc.want)
				}
			})
		}
		t.Run("legacy unlimited limit", func(t *testing.T) {
			unlimited := scanLimits
			unlimited.DeleteByPrefixDefaultLimit, unlimited.DeleteByPrefixMaxLimit = 0, 0
			s.WithScanLimits(unlimited)
			defer s.WithScanLimits(scanLimits)
			got, err := s.Public().DeleteEdgesByPrefix(ctx, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "a", DryRun: true})
			if err != nil || got.GetDeleted() != 4 {
				t.Fatalf("unlimited dry run = %v, %v, want 4", got, err)
			}
		})
		if got := db.CommittedRevision(); got != revision {
			t.Fatalf("dry run advanced the durable revision from %d to %d", revision, got)
		}
	})
	var all []string
	page := &pb.ScanVerticesRequest{Limit: 1, Order: pb.ScanOrder_SCAN_ORDER_DESC}
	for {
		resp, err := s.ScanVertices(scoped, page)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range resp.GetVertices() {
			all = append(all, v.GetKey())
		}
		page.Cursor = resp.GetNextCursor()
		if len(page.Cursor) == 0 {
			break
		}
		page.Limit = largeScanLimit
	}
	if !slices.Equal(all, []string{"c", "b\x00", "a"}) {
		t.Fatalf("vertex pages=%q", all)
	}
	keys, err := s.ScanVertexKeys(scoped, &pb.ScanVertexKeysRequest{Prefix: "b", Limit: 1})
	if err != nil || !slices.Equal(keys.GetKeys(), []string{"b\x00"}) || len(keys.GetNextCursor()) != 0 {
		t.Fatalf("keys=%v err=%v", keys, err)
	}
	keyPage := &pb.ScanVertexKeysRequest{Prefix: "b", Order: pb.ScanOrder_SCAN_ORDER_DESC, Limit: 1}
	firstKeys, err := s.ScanVertexKeys(ctx, keyPage)
	if err != nil || !slices.Equal(firstKeys.GetKeys(), []string{"b\x00"}) || len(firstKeys.GetNextCursor()) == 0 {
		t.Fatalf("descending key first page = %v, %v", firstKeys, err)
	}
	keyPage.Cursor, keyPage.Limit = firstKeys.GetNextCursor(), largeScanLimit
	lastKeys, err := s.ScanVertexKeys(ctx, keyPage)
	if err != nil || !slices.Equal(lastKeys.GetKeys(), []string{"b"}) || len(lastKeys.GetNextCursor()) != 0 {
		t.Fatalf("descending key continuation = %v, %v", lastKeys, err)
	}
	var heads []string
	edgePage := &pb.ScanEdgesRequest{TailPrefix: "a", Limit: 1}
	for {
		resp, err := s.ScanEdges(scoped, edgePage)
		if err != nil {
			t.Fatal(err)
		}
		for _, edge := range resp.GetEdges() {
			heads = append(heads, edge.GetHead())
		}
		edgePage.Cursor = resp.GetNextCursor()
		if len(edgePage.Cursor) == 0 {
			break
		}
		edgePage.Limit = largeScanLimit
	}
	if !slices.Equal(heads, []string{"a", "c"}) {
		t.Fatalf("edge pages=%q", heads)
	}
	for _, tc := range []struct {
		weighting pb.Weighting
		edge      float32
	}{
		{pb.Weighting_WEIGHTING_RAW, 4},
		{pb.Weighting_WEIGHTING_TFIDF, 4},
		{pb.Weighting_WEIGHTING_BM25, float32(search.BM25Score(4, 7, 1, 1, 7, search.DefaultBM25K1, search.DefaultBM25B))},
	} {
		walk, err := s.Illuminate(scoped, &pb.IlluminateRequest{
			Seed: "a", VertexPrefix: "c", Weighting: tc.weighting,
			Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}},
		})
		if err != nil || len(walk.GetGraph().GetEdges()) != 1 || len(walk.GetGraph().GetVertices()) != 2 ||
			walk.GetGraph().GetEdges()[0].GetHead() != "c" || walk.GetGraph().GetEdges()[0].GetWeight() != tc.edge {
			t.Fatalf("stored %v traversal = %v, %v", tc.weighting, walk, err)
		}
		rank, err := s.Illuminate(scoped, &pb.IlluminateRequest{
			Seed: "a", VertexPrefix: "c", Weighting: tc.weighting,
			Params: &pb.IlluminateRequest_Ppr{Ppr: &pb.PprParams{TopN: 1}},
		})
		if err != nil || len(rank.GetGraph().GetEdges()) != 1 || len(rank.GetGraph().GetVertices()) != 2 ||
			rank.GetGraph().GetEdges()[0].GetHead() != "c" || rank.GetGraph().GetEdges()[0].GetWeight() <= 0 {
			t.Fatalf("stored %v PageRank = %v, %v", tc.weighting, rank, err)
		}
		community, err := s.Illuminate(scoped, &pb.IlluminateRequest{
			Seed: "a", VertexPrefix: "c", Weighting: tc.weighting,
			Params: &pb.IlluminateRequest_Community{Community: &pb.LocalCommunityParams{MaxSize: 2}},
		})
		if err != nil || len(community.GetGraph().GetEdges()) != 2 || len(community.GetGraph().GetVertices()) != 2 {
			t.Fatalf("stored %v community = %v, %v", tc.weighting, community, err)
		}
	}
	degrees, err := s.TopVerticesByDegree(scoped, &pb.TopVerticesByDegreeRequest{Prefix: "a", K: 1})
	if err != nil || len(degrees.GetEntries()) != 1 || degrees.GetEntries()[0].GetDegree() != 2 ||
		degrees.GetEntries()[0].GetWeightedDegree() != 8 {
		t.Fatalf("stored OUT degree = %v, %v", degrees, err)
	}
	for _, tc := range []struct {
		dir    pb.TopVerticesByDegreeRequest_Direction
		degree uint64
	}{
		{pb.TopVerticesByDegreeRequest_DIRECTION_IN, 1},
		{pb.TopVerticesByDegreeRequest_DIRECTION_BOTH, 3},
	} {
		got, err := s.TopVerticesByDegree(scoped, &pb.TopVerticesByDegreeRequest{Prefix: "a", K: 1, Direction: tc.dir})
		if err != nil || len(got.GetEntries()) != 1 || got.GetEntries()[0].GetDegree() != tc.degree ||
			got.GetEntries()[0].GetWeightedDegree() != 4*float64(tc.degree) {
			t.Fatalf("stored %v degree = %v, %v", tc.dir, got, err)
		}
	}
	// The seed, edge-key scan, endpoint header, edge header and three
	// Source rows leave the final Vertex attachment as the eighth charge.
	walkRequest := &pb.IlluminateRequest{
		Seed: "a", VertexPrefix: "c", Weighting: pb.Weighting_WEIGHTING_RAW,
		Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}},
	}
	s.WithTraversalLimits(TraversalLimits{WorkBudget: graphcache.PPRWorkBudget{MaxTouchedEdges: 7}})
	if partial, err := s.Illuminate(scoped, walkRequest); partial != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("stored traversal gave a partial graph at its row boundary = %v, %v", partial, err)
	}
	s.WithTraversalLimits(TraversalLimits{WorkBudget: graphcache.PPRWorkBudget{MaxTouchedEdges: 8}})
	walk, err := s.Illuminate(scoped, walkRequest)
	if err != nil || len(walk.GetGraph().GetVertices()) != 2 || !slices.ContainsFunc(walk.GetGraph().GetVertices(), func(vertex *pb.Vertex) bool {
		return proto.Equal(vertex, walkValue)
	}) {
		t.Fatalf("stored traversal at its exact row allowance = %v, %v", walk, err)
	}
	s.WithTraversalLimits(TraversalLimits{WorkBudget: graphcache.PPRWorkBudget{MaxTouchedEdges: 1}})
	if partial, err := s.TopVerticesByDegree(scoped, &pb.TopVerticesByDegreeRequest{Prefix: "a", K: 1}); partial != nil ||
		connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("stored degree budget = %v, %v", partial, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = s.GetVertex(ctx, &pb.GetVertexRequest{Key: "missing"})
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("closed DB became a miss: %v", err)
	}
}

func TestStoredGraphReadWorkBoundsOrderedSources(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	public := executor.Public()
	short := &pb.Edge{Tail: "work:tail", Head: "work:short", Weight: 1}
	long := &pb.Edge{Tail: "work:tail", Head: "work:long", Weight: 1}
	if _, err := public.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{short, long}}); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		if _, err := public.AddEdge(ctx, &pb.AddEdgeRequest{Edge: long}); err != nil {
			t.Fatal(err)
		}
	}
	shortKey := &pb.EdgeKey{Tail: short.GetTail(), Head: short.GetHead()}
	longKey := &pb.EdgeKey{Tail: long.GetTail(), Head: long.GetHead()}

	executor.WithGraphReadWorkLimit(8)
	control, err := public.GetEdges(ctx, &pb.GetEdgesRequest{Edges: []*pb.EdgeKey{shortKey}})
	if err != nil || len(control.GetEdges()) != 1 || control.GetEdges()[0].GetWeight() != 1 {
		t.Fatalf("one-Source control = %v, %v", control, err)
	}
	got, err := public.GetEdges(ctx, &pb.GetEdgesRequest{Edges: []*pb.EdgeKey{shortKey, longKey}})
	if got != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("over-limit point batch returned %v, %v", got, err)
	}
	scan, err := public.ScanEdges(ctx, &pb.ScanEdgesRequest{TailPrefix: long.GetTail(), HeadPrefix: long.GetHead(), Limit: 1})
	if scan != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("over-limit Edge scan returned %v, %v", scan, err)
	}
	if pins := runtime.GraphStore().StorageObservation().GraphReadViews; pins != 0 {
		t.Fatalf("refused Edge read left %d pins", pins)
	}
	executor.WithGraphReadWorkLimit(128)
	scan, err = public.ScanEdges(ctx, &pb.ScanEdgesRequest{TailPrefix: long.GetTail(), HeadPrefix: long.GetHead(), Limit: 1})
	if err != nil || len(scan.GetEdges()) != 1 || scan.GetEdges()[0].GetWeight() != 13 || len(scan.GetNextCursor()) != 0 {
		t.Fatalf("Edge scan with sufficient work = %v, %v", scan, err)
	}
}
