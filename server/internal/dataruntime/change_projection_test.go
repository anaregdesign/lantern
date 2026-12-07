package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/lantern/server/internal/security"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestChangeProjectionExactScopesAndCurrentImage(t *testing.T) {
	rules := []security.PermissionRule{}
	for i, action := range []security.Action{security.CDCIdentity, security.CDCValue, security.VertexRead} {
		rules = append(rules, dataAccessRule(string(rune('a'+i)), action, "orders:public:"))
	}
	access := dataAccessFixture(t, rules)
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	svc := NewExecutor(cache).WithDataNamespace().WithDataAuthorization(time.Now)
	ctx := t.Context()
	for _, key := range []string{"orders:public:1", "orders:private:1", "orders:unreadable:1", "other:1"} {
		if err := cache.PutVertex("data:"+key, &pb.Vertex{Key: "data:" + key, Value: &pb.Vertex_String_{String_: "current-" + key}}); err != nil {
			t.Fatal(err)
		}
	}
	mutation := &pb.Mutation{Origin: bytes.Repeat([]byte{1}, 16), Seq: 1, Hlc: &pb.HLCTimestamp{NodeId: bytes.Repeat([]byte{1}, 16)}, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "data:orders:public:1"}, {Key: "data:orders:private:1"}, {Key: "data:orders:unreadable:1"}, {Key: "data:other:1"}, {Key: "sys:control"}}}}}}
	for _, projection := range []pb.ChangeProjection{pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, pb.ChangeProjection_CHANGE_PROJECTION_VALUE} {
		p := newChangeProjection(svc, &pb.WatchChangesRequest{Prefix: "orders:", Projection: projection}, access)
		var frames []*pb.WatchChangesResponse
		advanced := 0
		wantItems := 1
		if projection == pb.ChangeProjection_CHANGE_PROJECTION_VALUE {
			wantItems = 1
		}
		err := p.project(ctx, mutation, func(visible bool) ([]byte, error) {
			if !visible {
				t.Fatal("visible progress omitted")
			}
			advanced++
			return []byte("opaque"), nil
		}, func(frame *pb.WatchChangesResponse) error { frames = append(frames, frame); return nil })
		if err != nil || advanced != 1 || len(frames) != 1 || len(frames[0].Invalidations) != wantItems || string(frames[0].Cursor) != "opaque" {
			t.Fatal(projection, frames, advanced, err)
		}
		for _, item := range frames[0].Invalidations {
			if strings.HasPrefix(item.GetVertexKey(), "data:") || strings.HasPrefix(item.GetVertexKey(), "sys:") {
				t.Fatal("physical/system identity leaked", item)
			}
			if projection == pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY && item.GetCurrentImage() != nil {
				t.Fatal("identity mode exposed a value", item)
			}
			if projection == pb.ChangeProjection_CHANGE_PROJECTION_VALUE && (item.GetVertex() == nil || item.GetVertex().GetKey() != item.GetVertexKey() || item.GetVertex().GetString_() != "current-"+item.GetVertexKey()) {
				t.Fatal("value mode sampled outside current authorized image", item)
			}
		}
	}
	// Both endpoints must qualify independently; hidden-only mutations still
	// advance internal progress without an observable extra frame.
	edges := &pb.Mutation{Origin: mutation.Origin, Seq: 2, Hlc: mutation.Hlc, Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{DeleteEdges: &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: "data:orders:public:1", Head: "data:orders:private:1"}, {Tail: "data:orders:public:1", Head: "data:other:1"}}}}}}
	p := newChangeProjection(svc, &pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}, access)
	advanced := false
	if err := p.project(ctx, edges, func(visible bool) ([]byte, error) {
		if visible {
			t.Fatal("hidden progress requested an encrypted output")
		}
		advanced = true
		return nil, nil
	}, func(*pb.WatchChangesResponse) error { t.Fatal("hidden-only frame"); return nil }); err != nil || !advanced {
		t.Fatal("hidden progress", err)
	}
	// Predicate Deletes cannot prove exact victims and must require rebootstrap.
	edges.Op = &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgesByPrefix{DeleteEdgesByPrefix: &pb.DeleteEdgesByPrefixRequest{TailPrefix: "data:orders:"}}}
	if err := p.project(ctx, edges, func(bool) ([]byte, error) { t.Fatal("unproven progress advanced"); return nil, nil }, func(*pb.WatchChangesResponse) error { return nil }); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatal(err)
	}
}

func TestChangeProjectionUsesCommittedTarpRows(t *testing.T) {
	ctx := t.Context()
	rt, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	const tail, head, expired = "data:public:tail", "data:public:head", "data:public:expired"
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: tail, Value: &pb.Vertex_String_{String_: "previous"},
	}}); err != nil {
		t.Fatal(err)
	}

	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Hour).Round(0)
	elapsed := deadline.Add(-2 * time.Hour)
	tailValue := &pb.Vertex{Key: tail, Value: &pb.Vertex_String_{String_: "committed"}, Expiration: timestamppb.New(deadline)}
	expiredValue := &pb.Vertex{Key: expired, Expiration: timestamppb.New(elapsed)}
	edgeKey := graphstore.EdgeKey[string]{Tail: tail, Head: head}
	expiredEndpoint := graphstore.EdgeKey[string]{Tail: tail, Head: expired}
	// Write the selected cut independently of the resident read projection.
	// This makes a resident fallback observable even when the RPC succeeds.
	if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, tail, graphstore.Vertex[*pb.Vertex]{Value: tailValue, Expiration: deadline}),
			rows.PutVertex(w, gen, head, graphstore.Vertex[*pb.Vertex]{}),
			rows.PutVertex(w, gen, expired, graphstore.Vertex[*pb.Vertex]{Value: expiredValue, Expiration: elapsed}),
			rows.PutEdge(w, gen, edgeKey, graphstore.Edge{}),
			rows.ReplaceSource(w, gen, edgeKey, graphstore.SourceID{}, nil, &graphstore.Source{Weight: 7, Expiration: deadline}),
			rows.PutEdge(w, gen, expiredEndpoint, graphstore.Edge{}),
			rows.ReplaceSource(w, gen, expiredEndpoint, graphstore.SourceID{}, nil, &graphstore.Source{Weight: 3, Expiration: deadline}),
		)
	}); err != nil {
		t.Fatal(err)
	}

	p := newChangeProjection(executor, &pb.WatchChangesRequest{
		Prefix: "public:", Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE,
	}, nil)
	item, err := p.vertex(ctx, tail, nil)
	want := proto.Clone(tailValue).(*pb.Vertex)
	want.Key = "public:tail"
	if err != nil || item.GetVertexKey() != want.Key || !proto.Equal(item.GetVertex(), want) {
		t.Fatalf("current Tarp Vertex = %v/%v, want %v", item, err, want)
	}
	item.GetVertex().Key = "caller mutated"
	item, err = p.vertex(ctx, tail, nil)
	if err != nil || !proto.Equal(item.GetVertex(), want) {
		t.Fatalf("caller changed the next current image: %v/%v", item, err)
	}
	item, err = p.vertex(ctx, head, nil)
	if err != nil || item.GetVertex().GetKey() != "public:head" || !item.GetVertex().GetNil() {
		t.Fatalf("implicit Tarp Vertex = %v/%v", item, err)
	}
	item, err = p.vertex(ctx, expired, nil)
	if err != nil || item.GetVertexKey() != "public:expired" || item.GetCurrentImage() != nil {
		t.Fatalf("expired Tarp Vertex = %v/%v", item, err)
	}
	item, err = p.edge(ctx, &pb.EdgeKey{Tail: tail, Head: head}, nil)
	wantEdge := &pb.Edge{Tail: "public:tail", Head: "public:head", Weight: 7, Expiration: timestamppb.New(deadline)}
	if err != nil || !proto.Equal(item.GetEdge(), wantEdge) {
		t.Fatalf("current Tarp Edge = %v/%v, want %v", item, err, wantEdge)
	}
	item, err = p.edge(ctx, &pb.EdgeKey{Tail: tail, Head: expired}, nil)
	if err != nil || item.GetEdgeKey().GetHead() != "public:expired" || item.GetCurrentImage() != nil {
		t.Fatalf("Edge with an expired endpoint = %v/%v", item, err)
	}

	finish, err := executor.BeginSnapshotInstallChecked(ctx, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = finish(false) }()
	origin := rt.clock.NodeID()
	mutation := &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), origin), Op: &pb.MutationOp{
		Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: tailValue}},
	}}
	if err := p.project(ctx, mutation, func(bool) ([]byte, error) {
		t.Fatal("a faulted publication advanced the cursor")
		return nil, nil
	}, func(*pb.WatchChangesResponse) error {
		t.Fatal("a faulted publication sent an image")
		return nil
	}); connect.CodeOf(err) != connect.CodeUnavailable || err.Error() != changeSourceError(nil).Error() {
		t.Fatalf("faulted current image = %v, want a redacted retryable status", err)
	}
	if item, err := p.vertex(ctx, "data:private:other", nil); err != nil || item != nil {
		t.Fatalf("hidden identity reached the publication cut: %v/%v", item, err)
	}
	key := &pb.EdgeKey{Tail: tail, Head: head}
	noReserve := func(uint64) error {
		t.Fatal("faulted or IDENTITY Edge reached image admission")
		return nil
	}
	if item, err := p.edge(ctx, key, noReserve); item != nil || connect.CodeOf(err) != connect.CodeUnavailable || err.Error() != changeSourceError(nil).Error() {
		t.Fatalf("faulted Edge image = %v/%v, want a redacted retryable status", item, err)
	}
	identity := newChangeProjection(executor, &pb.WatchChangesRequest{
		Prefix: "public:", Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY,
	}, nil)
	if item, err := identity.edge(ctx, key, noReserve); err != nil || item.GetEdgeKey().GetTail() != "public:tail" || item.GetCurrentImage() != nil {
		t.Fatalf("IDENTITY Edge read the faulted cut: %v/%v", item, err)
	}
}

func TestChangeProjectionChargesStoredAttachmentsAcrossPendingFrames(t *testing.T) {
	ctx := t.Context()
	_, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	payload := bytes.Repeat([]byte{42}, 410<<10)
	vertices := make([]*pb.Vertex, 0, 4)
	for _, key := range []string{"data:watch:a", "data:watch:b", "data:watch:c", "data:watch:d"} {
		vertices = append(vertices, &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: payload}})
	}
	if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices}); err != nil {
		t.Fatal(err)
	}
	p := newChangeProjection(executor, &pb.WatchChangesRequest{Prefix: "watch:", Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE}, nil)
	mutation := testIdentityMutation(1, &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: vertices}}})
	var admitted []uint64
	charged := requestbudget.WithResponseMaterialization(ctx, func(n uint64) error { admitted = append(admitted, n); return nil })
	var frames []*pb.WatchChangesResponse
	if err := p.project(charged, mutation, func(bool) ([]byte, error) { return []byte("final"), nil }, func(frame *pb.WatchChangesResponse) error {
		frames = append(frames, frame)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(admitted) != 4 || admitted[0] < uint64(vertexFetchFactor*len(payload)) || admitted[1] <= admitted[0] || admitted[2] <= admitted[1] || admitted[3] != admitted[1] {
		t.Fatalf("attachment and pending-frame reservations = %v", admitted)
	}
	if len(frames) != 2 || len(frames[0].GetCursor()) != 0 || string(frames[1].GetCursor()) != "final" {
		t.Fatalf("materialization changed frame or cursor boundaries: %d frames", len(frames))
	}
	for _, frame := range frames {
		if len(frame.GetInvalidations()) != 2 || proto.Size(frame) > maxChangeFrameBytes {
			t.Fatal("materialization changed existing output limit")
		}
		for _, item := range frame.GetInvalidations() {
			if !bytes.Equal(item.GetVertex().GetBytes(), payload) || item.GetVertex().GetKey() != item.GetVertexKey() {
				t.Fatal("stored image changed during budgeted projection")
			}
		}
	}

	settlementErr := connect.NewError(connect.CodeInternal, errors.New("injected workspace settlement failure"))
	for _, tc := range []struct {
		name      string
		sendErr   error
		wantSends int
		wantErr   error
	}{
		{name: "settlement_after_final_send", wantSends: 2, wantErr: settlementErr},
		{name: "earlier_send_failure_takes_precedence", sendErr: context.Canceled, wantSends: 1, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var peak uint64
			var sends, finishes int
			sending := false
			work := requestbudget.WithResponseWorkspace(ctx, func(uint64) error {
				t.Fatal("durable VALUE used non-returnable materialization")
				return nil
			}, requestbudget.ResponseWorkspace{
				Reserve: func(n uint64) error {
					if finishes != 0 {
						t.Fatal("projection reserved credit after settlement")
					}
					peak = max(peak, n)
					return nil
				},
				Finish: func(retained uint64) error {
					finishes++
					if retained != 0 || sends != tc.wantSends || sending || peak == 0 {
						t.Fatalf("settled before sends unwound or retained output: sends=%d sending=%t peak=%d retained=%d", sends, sending, peak, retained)
					}
					return settlementErr
				},
			})
			err := p.project(work, mutation, func(visible bool) ([]byte, error) {
				if !visible || sends != 1 || tc.sendErr != nil || finishes != 0 {
					t.Fatal("cursor advanced before a complete projection")
				}
				return []byte("final"), nil
			}, func(frame *pb.WatchChangesResponse) error {
				sending = true
				defer func() { sending = false }()
				sends++
				if finishes != 0 || peak == 0 || len(frame.GetInvalidations()) != 2 ||
					sends == 1 && len(frame.GetCursor()) != 0 || sends == 2 && string(frame.GetCursor()) != "final" {
					t.Fatalf("send %d lost its projection credit, items or cursor boundary", sends)
				}
				return tc.sendErr
			})
			if !errors.Is(err, tc.wantErr) || finishes != 1 {
				t.Fatalf("projection returned %v and settled %d times, want %v and one settlement", err, finishes, tc.wantErr)
			}
		})
	}
}

func TestChangeProjectionChargesStoredEdgeFoldAcrossPendingFrame(t *testing.T) {
	ctx := t.Context()
	_, executor := newStagedGraphFirstVertexRuntime(t, t.TempDir())
	tail := "data:watch:" + strings.Repeat("t", 512)
	edges := []*pb.Edge{
		{Tail: tail, Head: "data:watch:" + strings.Repeat("a", 512), Weight: 1},
		{Tail: tail, Head: "data:watch:" + strings.Repeat("b", 512), Weight: 2},
	}
	if _, err := executor.PutEdges(ctx, &pb.PutEdgesRequest{Edges: edges}); err != nil {
		t.Fatal(err)
	}
	p := newChangeProjection(executor, &pb.WatchChangesRequest{
		Prefix: "watch:", Projection: pb.ChangeProjection_CHANGE_PROJECTION_VALUE,
	}, nil)
	mutation := func(edges []*pb.Edge) *pb.Mutation {
		return testIdentityMutation(1, &pb.MutationOp{Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{Edges: edges}}})
	}
	var initial, peak uint64
	observe := requestbudget.WithResponseMaterialization(ctx, func(n uint64) error {
		if initial == 0 {
			initial = n
		}
		peak = max(peak, n)
		return nil
	})
	image := func(frame *pb.WatchChangesResponse) error {
		items := frame.GetInvalidations()
		if len(items) != 1 || items[0].GetEdge().GetWeight() != 1 {
			t.Fatal("admitted fold changed the current Edge", frame)
		}
		return nil
	}
	if err := p.project(observe, mutation(edges[:1]), func(bool) ([]byte, error) { return []byte("cursor"), nil }, image); err != nil || initial == 0 || peak <= initial {
		t.Fatalf("single image did not admit key work and row overlap: first=%d peak=%d err=%v", initial, peak, err)
	}
	refusal := connect.NewError(connect.CodeResourceExhausted, errors.New("image workspace"))
	limited := requestbudget.WithResponseMaterialization(ctx, func(n uint64) error {
		if n > peak {
			return refusal
		}
		return nil
	})
	if err := p.project(limited, mutation(edges), func(bool) ([]byte, error) {
		t.Fatal("refused Edge fold advanced its event cursor")
		return nil, nil
	}, func(*pb.WatchChangesResponse) error {
		t.Fatal("refused Edge fold sent a partial pending frame")
		return nil
	}); !errors.Is(err, refusal) {
		t.Fatalf("second Edge was admitted without its pending frame: %v", err)
	}
}

func BenchmarkChangeProjectionMixedScopes(b *testing.B) {
	for _, hidden := range []bool{false, true} {
		name := "visible"
		if hidden {
			name = "hidden_heavy"
		}
		b.Run(name, func(b *testing.B) {
			cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			p := newChangeProjection(NewExecutor(cache), &pb.WatchChangesRequest{Prefix: "orders:", Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}, nil)
			vertices := make([]*pb.Vertex, 100)
			for i := range vertices {
				key := "data:orders:visible"
				if hidden && i > 0 {
					key = "data:private:hidden"
				}
				vertices[i] = &pb.Vertex{Key: key}
			}
			m := &pb.Mutation{Origin: bytes.Repeat([]byte{1}, 16), Seq: 1, Hlc: &pb.HLCTimestamp{NodeId: bytes.Repeat([]byte{1}, 16)}, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: vertices}}}}
			b.ReportAllocs()
			for b.Loop() {
				if err := p.project(context.Background(), m, func(bool) ([]byte, error) { return nil, nil }, func(frame *pb.WatchChangesResponse) error { _ = proto.Size(frame); return nil }); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestChangeProjectionUsesTypedReadOnBothEndpoints(t *testing.T) {
	for _, value := range []bool{false, true} {
		for _, readable := range []bool{false, true} {
			rules := []security.PermissionRule{dataAccessRule("write-users", security.VertexWrite, "users:")}
			if readable {
				rules = append(rules,
					dataAccessRule("read-users", security.VertexRead, "users:"),
					dataAccessRule("read-targets", security.VertexRead, "targets:public:"))
			}
			projection := pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY
			if value {
				projection = pb.ChangeProjection_CHANGE_PROJECTION_VALUE

			}
			access := dataAccessFixture(t, rules)
			cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			svc := NewExecutor(cache).WithDataNamespace().WithDataAuthorization(time.Now)
			ctx := t.Context()
			p := newChangeProjection(svc, &pb.WatchChangesRequest{Projection: projection}, access)
			for _, test := range []struct {
				tail, head string
				allowed    bool
			}{
				{"users:1", "targets:public:1", true},
				{"targets:public:1", "users:1", true},
				{"users:1", "users:2", true},
				{"users:1", "targets:private:1", false},
				{"users:1", "outside:1", false},
			} {
				cache.AddEdge("data:"+test.tail, "data:"+test.head, 7)
				item, err := p.edge(ctx, &pb.EdgeKey{Tail: "data:" + test.tail, Head: "data:" + test.head}, func(uint64) error {
					t.Fatal("standalone projection reached stored read admission")
					return nil
				})
				if err != nil || (item != nil) != (test.allowed && readable) || item != nil && (item.GetCurrentImage() != nil) != value {
					t.Fatal("CDC did not intersect both endpoint reads and independent capabilities", value, readable, test, item, err)
				}
			}
		}
	}
}
