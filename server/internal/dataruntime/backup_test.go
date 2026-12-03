package dataruntime

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphcache"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// recordingSender captures the BackupSnapshotResponse frames a handler streams.
type recordingSender struct {
	records []*pb.BackupSnapshotResponse
	onSend  func(*pb.BackupSnapshotResponse) error
}

func (s *recordingSender) Send(r *pb.BackupSnapshotResponse) error {
	if s.onSend != nil {
		if err := s.onSend(r); err != nil {
			return err
		}
	}
	s.records = append(s.records, r)
	return nil
}

func splitBackupSnapshotResponses(recs []*pb.BackupSnapshotResponse) (map[string]*pb.Vertex, map[string]*pb.Edge) {
	vs := map[string]*pb.Vertex{}
	es := map[string]*pb.Edge{}
	for _, r := range recs {
		switch x := r.GetRecord().(type) {
		case *pb.BackupSnapshotResponse_Vertex:
			vs[x.Vertex.GetKey()] = x.Vertex
		case *pb.BackupSnapshotResponse_Edge:
			es[x.Edge.GetTail()+"->"+x.Edge.GetHead()] = x.Edge
		}
	}
	return vs, es
}

func TestLanternService_BackupSnapshot(t *testing.T) {
	t.Run("WholeGraph", func(t *testing.T) {
		fb := newFakeBackend()
		fb.vertices["alice"] = &pb.Vertex{Key: "alice"}
		fb.vertices["bob"] = &pb.Vertex{Key: "bob"}
		fb.edges["alice"] = map[string]float32{"bob": 1.5}
		svc := NewExecutor(fb)

		sender := &recordingSender{}
		if err := svc.BackupSnapshot(context.Background(), &pb.BackupSnapshotRequest{}, sender); err != nil {
			t.Fatalf("BackupSnapshot: %v", err)
		}
		vs, es := splitBackupSnapshotResponses(sender.records)
		if len(vs) != 2 {
			t.Errorf("got %d vertices, want 2: %v", len(vs), vs)
		}
		if _, ok := vs["alice"]; !ok {
			t.Errorf("missing vertex alice")
		}
		e, ok := es["alice->bob"]
		if !ok {
			t.Fatalf("missing edge alice->bob: %v", es)
		}
		if e.GetWeight() != 1.5 {
			t.Errorf("edge weight = %v, want 1.5", e.GetWeight())
		}
		if e.Expiration != nil {
			t.Errorf("permanent edge should have nil expiration, got %v", e.Expiration)
		}
	})

	// vertex_prefix scopes the dump to the induced subgraph: only matching
	// vertices, and only edges whose BOTH endpoints match.
	t.Run("PrefixInducedSubgraph", func(t *testing.T) {
		fb := newFakeBackend()
		fb.vertices["user:a"] = &pb.Vertex{Key: "user:a"}
		fb.vertices["user:b"] = &pb.Vertex{Key: "user:b"}
		fb.vertices["other:c"] = &pb.Vertex{Key: "other:c"}
		fb.edges["user:a"] = map[string]float32{"user:b": 1, "other:c": 2}
		svc := NewExecutor(fb)

		sender := &recordingSender{}
		err := svc.BackupSnapshot(context.Background(), &pb.BackupSnapshotRequest{VertexPrefix: "user:"}, sender)
		if err != nil {
			t.Fatalf("BackupSnapshot: %v", err)
		}
		vs, es := splitBackupSnapshotResponses(sender.records)
		if len(vs) != 2 {
			t.Errorf("got %d vertices, want 2 (user:a,user:b): %v", len(vs), vs)
		}
		if _, ok := vs["other:c"]; ok {
			t.Errorf("non-matching vertex other:c leaked into prefix backup")
		}
		if len(es) != 1 {
			t.Errorf("got %d edges, want 1 (user:a->user:b): %v", len(es), es)
		}
		if _, ok := es["user:a->user:b"]; !ok {
			t.Errorf("missing intra-prefix edge user:a->user:b")
		}
		if _, ok := es["user:a->other:c"]; ok {
			t.Errorf("edge to non-matching endpoint other:c leaked into prefix backup")
		}
	})
}

func TestLanternService_BackupSnapshotImplicitEndpoints(t *testing.T) {
	ctx := context.Background()
	cache := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	svc := NewExecutor(cache).WithDataNamespace()
	expiration := time.Now().Add(time.Minute).UTC()

	vertices, _, err := svc.mapDataRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "m-value", Value: &pb.Vertex_String_{String_: "kept"}},
		{Key: "other-value", Value: &pb.Vertex_String_{String_: "outside"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutVertices(ctx, vertices.(*pb.PutVerticesRequest)); err != nil {
		t.Fatal(err)
	}
	edges, _, err := svc.mapDataRequest(&pb.PutEdgesRequest{Edges: []*pb.Edge{{
		Tail: "m-tail", Head: "m-head", Weight: 1, Expiration: timestamppb.New(expiration),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutEdges(ctx, edges.(*pb.PutEdgesRequest)); err != nil {
		t.Fatal(err)
	}
	physicalTail := edges.(*pb.PutEdgesRequest).GetEdges()[0].GetTail()
	if value, live := cache.GetVertex(physicalTail); !live || value != nil {
		t.Fatalf("implicit endpoint value = (%v, %v), want live nil payload", value, live)
	}
	request, _, err := svc.mapDataRequest(&pb.BackupSnapshotRequest{VertexPrefix: "m-"})
	if err != nil {
		t.Fatal(err)
	}
	sender := &recordingSender{}
	if err := svc.BackupSnapshot(ctx, request.(*pb.BackupSnapshotRequest), dataBackupSender{ctx: ctx, service: svc, next: sender}); err != nil {
		t.Fatalf("public BackupSnapshot of implicit endpoints: %v", err)
	}
	vs, es := splitBackupSnapshotResponses(sender.records)
	if len(vs) != 3 || len(es) != 1 {
		t.Fatalf("prefix snapshot returned %d vertices/%d edges, want 3/1", len(vs), len(es))
	}
	for _, key := range []string{"m-tail", "m-head"} {
		vertex := vs[key]
		if vertex == nil || !vertex.GetNil() || vertex.GetExpiration() == nil || !vertex.GetExpiration().AsTime().Equal(expiration) {
			t.Fatalf("implicit endpoint %q lost logical identity, nil value or absolute expiration: %v", key, vertex)
		}
	}
	if vertex := vs["m-value"]; vertex == nil || vertex.GetString_() != "kept" {
		t.Fatalf("explicit value changed: %v", vertex)
	}
	if vs["other-value"] != nil {
		t.Fatal("out-of-prefix vertex escaped the snapshot")
	}
	if edge := es["m-tail->m-head"]; edge == nil || edge.GetWeight() != 1 || !edge.GetExpiration().AsTime().Equal(expiration) {
		t.Fatalf("folded edge changed: %v", edge)
	}
	if value, live := cache.GetVertex(physicalTail); !live || value != nil {
		t.Fatal("backup rewrote the stored implicit endpoint payload")
	}
	physicalValue := vertices.(*pb.PutVerticesRequest).GetVertices()[0].GetKey()
	if value, _ := cache.GetVertex(physicalValue); value.GetKey() != physicalValue {
		t.Fatal("public frame conversion rewrote the stored physical identity")
	}
}

func TestLanternService_BackupSnapshotFailsClosedUntilVerifiedSnapshot(t *testing.T) {
	fb := newFakeBackend()
	fb.vertices["tail"] = &pb.Vertex{Key: "tail"}
	fb.vertices["head"] = &pb.Vertex{Key: "head"}
	fb.edges["tail"] = map[string]float32{"head": 1}
	svc := NewExecutor(fb)
	ctx := context.Background()
	finish, err := svc.BeginSnapshotInstall()
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"active", "failed"} {
		if stage == "failed" {
			finish(false)
		}
		sender := &recordingSender{}
		err := svc.BackupSnapshot(ctx, &pb.BackupSnapshotRequest{}, sender)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || len(sender.records) != 0 {
			t.Fatalf("backup during %s install = (%v, %d records), want FailedPrecondition without frames",
				stage, err, len(sender.records))
		}
	}
	retry, err := svc.BeginSnapshotInstall()
	if err != nil {
		t.Fatal(err)
	}
	retry(true)
	sender := &recordingSender{}
	if err := svc.BackupSnapshot(ctx, &pb.BackupSnapshotRequest{}, sender); err != nil {
		t.Fatalf("backup after verified retry: %v", err)
	}
	_, edges := splitBackupSnapshotResponses(sender.records)
	if len(edges) != 1 || edges["tail->head"].GetWeight() != 1 {
		t.Fatalf("backup after retry edges = %+v, want tail->head weight 1", edges)
	}
}

func TestLanternService_BackupSnapshotDetachesVerticesBeforeSend(t *testing.T) {
	fb := newFakeBackend()
	source := &pb.Vertex{Key: "kept", Value: &pb.Vertex_String_{String_: "before"}}
	fb.vertices["kept"] = source
	svc := NewExecutor(fb)
	sender := &recordingSender{onSend: func(frame *pb.BackupSnapshotResponse) error {
		finish := beginSnapshotInstallDuringSend(t, svc)
		defer finish(false)
		source.Value = &pb.Vertex_String_{String_: "during-replay"}
		if got := frame.GetVertex().GetString_(); got != "before" {
			t.Fatalf("backup frame retained a mutable cache vertex: %q", got)
		}
		return nil
	}}
	if err := svc.BackupSnapshot(context.Background(), &pb.BackupSnapshotRequest{}, sender); err != nil {
		t.Fatal(err)
	}
	if len(sender.records) != 1 || sender.records[0].GetVertex().GetString_() != "before" {
		t.Fatalf("off-lock backup emitted mutable vertex frames: %+v", sender.records)
	}
}

func TestLanternService_BackupSnapshotFoldedInfinityRestoresDirectly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		weight float32
		sign   int
	}{
		{"positive", math.MaxFloat32, 1},
		{"negative", -math.MaxFloat32, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			for _, key := range []string{"tail", "head"} {
				if err := cache.PutVertex(key, &pb.Vertex{Key: key}); err != nil {
					t.Fatal(err)
				}
				t.Run("historical NaN aggregate stays marked", func(t *testing.T) {
					cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
					svc := NewExecutor(cache)
					_, err := svc.RestoreEdges(context.Background(), &pb.PutEdgesRequest{Edges: []*pb.Edge{{
						Tail: "old-tail", Head: "old-head", Weight: float32(math.NaN()),
					}}})
					if err != nil {
						t.Fatal(err)
					}
					snapshot := cache.SnapshotEdges()
					if len(snapshot) != 1 || len(snapshot[0].Contributions) != 1 ||
						!snapshot[0].Contributions[0].DerivedAggregate ||
						!math.IsNaN(float64(snapshot[0].Contributions[0].Weight)) {
						t.Fatalf("historical NaN backup aggregate lost provenance: %+v", snapshot)
					}
					got, err := svc.GetEdge(context.Background(), &pb.GetEdgeRequest{Tail: "old-tail", Head: "old-head"})
					if err != nil || !math.IsNaN(float64(got.GetEdge().GetWeight())) {
						t.Fatalf("historical NaN aggregate read = (%+v, %v)", got, err)
					}
				})
			}
			for range 2 {
				cache.AddEdgeWithExpiration("tail", "head", tc.weight, time.Now().Add(time.Hour))
			}
			sender := &recordingSender{}
			if err := NewExecutor(cache).BackupSnapshot(context.Background(), &pb.BackupSnapshotRequest{}, sender); err != nil {
				t.Fatal(err)
			}
			_, edges := splitBackupSnapshotResponses(sender.records)
			folded := edges["tail->head"]
			if folded == nil || !math.IsInf(float64(folded.GetWeight()), tc.sign) {
				t.Fatalf("finite contributions folded into %v, want %s Infinity", folded, tc.name)
			}

			restored := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			svc := NewExecutor(restored)
			request := &pb.PutEdgesRequest{Edges: []*pb.Edge{folded}}
			if _, err := svc.PutEdges(context.Background(), request); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("public PutEdges of derived Infinity = %v, want InvalidArgument", err)
			}
			if _, live := restored.GetWeight("tail", "head"); live {
				t.Fatal("rejected public PutEdges changed the restored graph")
			}
			if _, err := svc.RestoreEdges(context.Background(), request); err != nil {
				t.Fatalf("direct startup RestoreEdges of derived Infinity: %v", err)
			}
			snapshot := restored.SnapshotEdges()
			if len(snapshot) != 1 || len(snapshot[0].Contributions) != 1 ||
				!snapshot[0].Contributions[0].DerivedAggregate ||
				!math.IsInf(float64(snapshot[0].Contributions[0].Weight), tc.sign) {
				t.Fatalf("restore lost folded aggregate provenance: %+v", snapshot)
			}
			got, err := svc.GetEdge(context.Background(), &pb.GetEdgeRequest{Tail: "tail", Head: "head"})
			if err != nil || !math.IsInf(float64(got.GetEdge().GetWeight()), tc.sign) {
				t.Fatalf("restored folded edge = (%+v, %v), want %s Infinity", got, err, tc.name)
			}
		})
	}
}

func TestStoredBackupPinsReadCutAcrossConcurrentWrite(t *testing.T) {
	_, s := openTarpTestRuntime(t, t.TempDir(), 16)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, key := range []string{"app/a", "app/b", "app/hidden", "other"} {
		if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "original"}}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"app/b", "app/hidden", "other"} {
		if _, err := s.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "app/a", Head: key, Weight: 2}, {Tail: "app/a", Head: key, Weight: 3}}}); err != nil {
			t.Fatal(err)
		}
	}
	intervals := []graphcache.KeyRange{{Lower: "app/a", Upper: "app/c"}}
	scope, err := graphcache.NewQueryView(intervals, intervals)
	if err != nil {
		t.Fatal(err)
	}
	sender := &recordingSender{}
	sender.onSend = func(*pb.BackupSnapshotResponse) error {
		sender.onSend = nil
		written := make(chan error, 1)
		go func() { _, err := s.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "app/b"}); written <- err }()
		select {
		case err := <-written:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := s.BackupSnapshot(graphcache.WithQueryView(ctx, scope), &pb.BackupSnapshotRequest{VertexPrefix: "app/"}, sender); err != nil {
		t.Fatal(err)
	}
	vs, es := splitBackupSnapshotResponses(sender.records)
	if len(vs) != 2 || vs["app/b"].GetString_() != "original" || len(es) != 1 || es["app/a->app/b"].GetWeight() != 5 {
		t.Fatalf("wrong pinned or scoped snapshot: vertices=%v edges=%v", vs, es)
	}
	if _, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: "app/b"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("new cut still contains deleted vertex: %v", err)
	}
}

func TestStoredBackupAdmissionReleasesCredits(t *testing.T) {
	runtime, s := openTarpTestRuntime(t, t.TempDir(), 16)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "kept"}}); err != nil {
		t.Fatal(err)
	}
	request := &pb.BackupSnapshotRequest{}
	backup := s.Public().BackupSnapshot
	start := func(callCtx context.Context) <-chan error {
		t.Helper()
		entered, finished := make(chan struct{}), make(chan error, 1)
		go func() {
			finished <- backup(callCtx, request, &recordingSender{onSend: func(*pb.BackupSnapshotResponse) error {
				close(entered)
				<-callCtx.Done()
				return callCtx.Err()
			}})
		}()
		select {
		case <-entered:
		case err := <-finished:
			t.Fatalf("backup ended before taking a cut: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return finished
	}
	stop := func(cancel context.CancelFunc, finished <-chan error) {
		t.Helper()
		cancel()
		select {
		case err := <-finished:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled backup = %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	firstCtx, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	first := start(firstCtx)
	secondCtx, stopSecond := context.WithCancel(ctx)
	defer stopSecond()
	second := start(secondCtx)
	func() {
		// A saturated backup returns before even waiting for publication.
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		rejected := make(chan error, 1)
		sender := &recordingSender{}
		go func() { rejected <- backup(ctx, request, sender) }()
		select {
		case err := <-rejected:
			if connect.CodeOf(err) != connect.CodeResourceExhausted || len(sender.records) != 0 {
				t.Fatalf("saturated backup = %v, frames=%d", err, len(sender.records))
			}
		case <-ctx.Done():
			t.Fatal("saturated backup waited for the publication cut")
		}
	}()
	if got := runtime.exportWork.count(logicalBackupWork); got != 2 {
		t.Fatalf("active backups after rejection = %d, want 2", got)
	}
	stop(stopSecond, second)
	sendErr := errors.New("test send failed")
	failed := &recordingSender{onSend: func(*pb.BackupSnapshotResponse) error { return sendErr }}
	if err := backup(ctx, request, failed); !errors.Is(err, sendErr) {
		t.Fatalf("backup after cancel = %v, want send error", err)
	}
	success := &recordingSender{}
	if err := backup(ctx, request, success); err != nil || len(success.records) != 1 {
		t.Fatalf("backup after send error = %v, frames=%d", err, len(success.records))
	}
	stop(stopFirst, first)
	if got := runtime.exportWork.count(logicalBackupWork); got != 0 {
		t.Fatalf("active backups after all callers returned = %d", got)
	}
	if err := backup(firstCtx, request, &recordingSender{}); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("pre-canceled backup = %v", err)
	}
	if got := runtime.exportWork.count(logicalBackupWork); got != 0 {
		t.Fatalf("pre-canceled backup retained %d credits", got)
	}
}

func TestStoredBackupAdmissionPreservesSnapshotStandby(t *testing.T) {
	runtime, s := openTarpTestRuntime(t, t.TempDir(), 16)
	ctx := t.Context()
	finish, err := s.BeginSnapshotInstall()
	if err != nil {
		t.Fatal(err)
	}
	requests := []*pb.BackupSnapshotRequest{
		{},
		{VertexPrefix: strings.Repeat("x", tarpstorage.GraphMaxRecordBytes+1)},
	}
	check := func(stage string) {
		t.Helper()
		for _, request := range requests {
			sender := &recordingSender{}
			if err := s.Public().BackupSnapshot(ctx, request, sender); connect.CodeOf(err) != connect.CodeFailedPrecondition || len(sender.records) != 0 {
				t.Errorf("%s backup with %d prefix bytes = %v, frames=%d", stage, len(request.GetVertexPrefix()), err, len(sender.records))
			}
			if got := runtime.exportWork.count(logicalBackupWork); got != 0 {
				t.Errorf("%s backup retained %d credits", stage, got)
			}
		}
	}
	check("install active")
	finish(false)
	check("install unverified")
}

func TestStoredNamespacedBackupPrefixPreservesEmptyAndValidation(t *testing.T) {
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	ctx := t.Context()
	public := executor.Public()
	if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "kept"}}); err != nil {
		t.Fatal(err)
	}
	request := &pb.BackupSnapshotRequest{VertexPrefix: "ke"}
	sender := &recordingSender{}
	if err := public.BackupSnapshot(ctx, request, sender); err != nil || len(sender.records) != 1 || sender.records[0].GetVertex().GetKey() != "kept" {
		t.Fatalf("logical prefix returned %d frames: %v", len(sender.records), err)
	}
	request.VertexPrefix = strings.Repeat("x", tarpstorage.GraphMaxRecordBytes-len(keyspace.DataPrefix)+1)
	sender = &recordingSender{}
	if err := public.BackupSnapshot(ctx, request, sender); err != nil || len(sender.records) != 0 {
		t.Fatalf("prefix beyond physical key size returned %d frames: %v", len(sender.records), err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := public.BackupSnapshot(canceled, request, sender); connect.CodeOf(err) != connect.CodeCanceled || len(sender.records) != 0 {
		t.Fatalf("impossible prefix bypassed cancellation: %d frames, %v", len(sender.records), err)
	}
	request.VertexPrefix = "\xff"
	if err := public.BackupSnapshot(canceled, request, sender); connect.CodeOf(err) != connect.CodeInvalidArgument || !errors.Is(err, keyspace.ErrInvalidKey) {
		t.Fatalf("invalid logical prefix lost namespace error precedence: %v", err)
	}
	if active := runtime.exportWork.count(logicalBackupWork); active != 0 {
		t.Fatalf("finished requests left %d exports admitted", active)
	}
}
