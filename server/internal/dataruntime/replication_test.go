package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
)

type blockedDeleteSnapshotBackend struct {
	Backend
	cache   *graphcache.GraphCache[string, *pb.Vertex]
	entered chan struct{}
	release chan struct{}
}

type blockedAddSnapshotBackend struct {
	Backend
	cache   *graphcache.GraphCache[string, *pb.Vertex]
	entered chan struct{}
	release chan struct{}
}

type blockedLocalPutSnapshotBackend struct {
	Backend
	cache   *graphcache.GraphCache[string, *pb.Vertex]
	entered chan struct{}
	release chan struct{}
}

func (b *blockedLocalPutSnapshotBackend) PutVerticesWithExpirationHLCOutcomesChecked(items []graphcache.VertexItem[string, *pb.Vertex], ts hlc.Timestamp, admission *graphcache.WriteAdmission) ([]graphcache.PutOutcome, error) {
	close(b.entered)
	<-b.release
	return b.cache.PutVerticesWithExpirationHLCOutcomesChecked(items, ts, admission)
}

func (b *blockedLocalPutSnapshotBackend) SnapshotReplication() graphcache.ReplicationSnapshot[string, *pb.Vertex] {
	return b.cache.SnapshotReplication()
}

func (b *blockedAddSnapshotBackend) AddEdgesWithAdmission(items []graphcache.EdgeItem[string], ts hlc.Timestamp, admission *graphcache.WriteAdmission) (graphcache.EdgeAddOutcomes, error) {
	close(b.entered)
	<-b.release
	return b.cache.AddEdgesWithAdmission(items, ts, admission)
}

func (b *blockedAddSnapshotBackend) SnapshotReplication() graphcache.ReplicationSnapshot[string, *pb.Vertex] {
	return b.cache.SnapshotReplication()
}

func (b *blockedDeleteSnapshotBackend) DeleteVertexHLC(key string, ts hlc.Timestamp, expiration time.Time) bool {
	close(b.entered)
	<-b.release
	return b.cache.DeleteVertexHLC(key, ts, expiration)
}

func (b *blockedDeleteSnapshotBackend) DeleteVerticesHLCDecisions(keys []string, ts hlc.Timestamp, expiration time.Time) graphcache.DeleteOutcomes {
	close(b.entered)
	<-b.release
	return b.cache.DeleteVerticesHLCDecisions(keys, ts, expiration)
}

func (b *blockedDeleteSnapshotBackend) SnapshotReplication() graphcache.ReplicationSnapshot[string, *pb.Vertex] {
	return b.cache.SnapshotReplication()
}

type replicationSnapshotRecorder struct {
	frames []*pb.SnapshotResponse
	onSend func(*pb.SnapshotResponse) error
}

func (s *replicationSnapshotRecorder) Send(frame *pb.SnapshotResponse) error {
	if s.onSend != nil {
		if err := s.onSend(frame); err != nil {
			return err
		}
	}
	s.frames = append(s.frames, frame)
	return nil
}

type replicationSnapshotCounter struct {
	frames int
	bytes  int
}

type replicationSubscribeRecorder struct {
	frames  chan *pb.SubscribeResponse
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (s *replicationSubscribeRecorder) Send(frame *pb.SubscribeResponse) error {
	if s.entered != nil {
		s.once.Do(func() { close(s.entered) })
		<-s.release
	}
	s.frames <- frame
	return nil
}

type replicationSubscribeStartMetrics struct{ started chan struct{} }

func (m *replicationSubscribeStartMetrics) OnSubscribeStarted()       { close(m.started) }
func (m *replicationSubscribeStartMetrics) OnSubscribeEnded()         {}
func (m *replicationSubscribeStartMetrics) OnSubscribeDropped(string) {}

type countedSubscribeProjection struct {
	mutation *pb.Mutation
	calls    int
}

func (p *countedSubscribeProjection) ReplicationMutation() (*pb.Mutation, error) {
	p.calls++
	return p.mutation, nil
}

type subscribeTestSender func(*pb.SubscribeResponse) error

func (send subscribeTestSender) Send(frame *pb.SubscribeResponse) error { return send(frame) }

func TestLanternReplicationService_SubscribeSizesItsSingleProjection(t *testing.T) {
	mutation := &pb.Mutation{
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: "large", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{0xbc}, 128<<10)},
		}}}},
	}
	want := &pb.SubscribeResponse{Event: &pb.SubscribeResponse_Mutation{Mutation: mutation}}
	size := proto.Size(want)
	for _, tc := range []struct {
		name    string
		limit   int
		allowed bool
	}{
		{name: "exact", limit: size, allowed: true},
		{name: "oversize", limit: size - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := mutationlog.New(mutationlog.Options{Capacity: 1})
			t.Cleanup(func() { _ = log.Close() })
			projection := &countedSubscribeProjection{mutation: mutation}
			if _, err := log.Append(projection, hlc.Timestamp{}); err != nil {
				t.Fatal(err)
			}
			replication := NewReplication(log, nil, nil)
			replication.frames = &certifiedReplicationFrames{maxBytes: tc.limit}
			stop := errors.New("test received projected frame")
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			err := replication.Subscribe(ctx, &pb.SubscribeRequest{}, subscribeTestSender(func(frame *pb.SubscribeResponse) error {
				if !tc.allowed || frame.GetMutation() != mutation || !proto.Equal(want, frame) {
					t.Fatal("unexpected Subscribe frame")
				}
				return stop
			}))
			if tc.allowed {
				if !errors.Is(err, stop) {
					t.Fatalf("exact limit did not deliver: %v", err)
				}
			} else {
				var sizeErr *replicationFrameSizeError
				if connect.CodeOf(err) != connect.CodeInternal || !errors.As(err, &sizeErr) || sizeErr.size != size || sizeErr.limit != tc.limit {
					t.Fatalf("oversize rejection: %v", err)
				}
			}
			if projection.calls != 1 {
				t.Fatalf("projected %d times, want one", projection.calls)
			}
		})
	}
}

func TestDurablePeerStatusRequiresScopeAboveOriginLimit(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	putFrom := func(origin hlc.NodeID) {
		t.Helper()
		if err := executor.ApplyMutation(ctx, &pb.Mutation{
			NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: 1,
			Hlc: newHLC(runtime.clock.Now().WallNs, origin),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: keyspace.DataPrefix + "shared"},
			}}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range maxInlinePeerOrigins {
		putFrom(hlc.NodeID{0x81, byte(i)})
	}
	replication := runtime.Replication()
	full := &pb.PeerStatusRequest{NamespaceFormat: keyspace.Version}
	if status, err := replication.PeerStatus(ctx, full); err != nil || len(status.GetOrigins()) != maxInlinePeerOrigins {
		t.Fatalf("complete status at diagnostic limit has %d rows: %v", len(status.GetOrigins()), err)
	}
	last := hlc.NodeID{0x82}
	putFrom(last)
	if status, err := replication.PeerStatus(ctx, full); status != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("oversized complete status = %v, %v", status, err)
	}
	point := &pb.PeerStatusRequest{NamespaceFormat: keyspace.Version, OriginScope: &pb.PeerStatusRequest_Origin{Origin: last[:]}}
	status, err := replication.PeerStatus(ctx, point)
	rows := status.GetOrigins()
	if err != nil || len(rows) != 1 || !bytes.Equal(rows[0].GetOrigin(), last[:]) || rows[0].GetLastSeq() != 1 {
		t.Fatalf("point status after limit = %v, %v", status, err)
	}
}

func TestLanternReplicationService_SubscribeAndPeerStatusWaitForPublication(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	backend := &blockedLocalPutSnapshotBackend{Backend: cache, cache: cache, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-backend.release:
		default:
			close(backend.release)
		}
	})
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	origin := hlc.NodeID{0x04}
	clock := hlc.New(origin, hlc.Options{})
	svc := NewExecutor(backend).WithReplication(log, clock, nil)
	metrics := &replicationSubscribeStartMetrics{started: make(chan struct{})}
	replication := NewReplication(log, backend, clock).WithOriginStates(svc).WithMetrics(metrics)

	putDone := make(chan error, 1)
	go func() {
		_, err := svc.PutVertices(context.Background(), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{
			Key: "held-put", Value: &pb.Vertex_String_{String_: "committed"}, Expiration: timestamppb.New(time.Now().Add(time.Minute)),
		}}})
		putDone <- err
	}()
	select {
	case <-backend.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("local Put did not reach the backend")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recorder := &replicationSubscribeRecorder{frames: make(chan *pb.SubscribeResponse, 2)}
	subscribeDone := make(chan error, 1)
	go func() { subscribeDone <- replication.Subscribe(ctx, &pb.SubscribeRequest{FromLocalSeq: 1}, recorder) }()
	statusDone := make(chan struct {
		response *pb.PeerStatusResponse
		err      error
	}, 1)
	go func() {
		response, err := replication.PeerStatus(context.Background(), &pb.PeerStatusRequest{})
		statusDone <- struct {
			response *pb.PeerStatusResponse
			err      error
		}{response, err}
	}()
	select {
	case <-metrics.started:
		t.Fatal("Subscribe registered across an in-progress Put")
	case status := <-statusDone:
		t.Fatalf("PeerStatus crossed an in-progress Put: %+v", status)
	case <-time.After(200 * time.Millisecond):
	}
	close(backend.release)
	if err := <-putDone; err != nil {
		t.Fatalf("PutVertices: %v", err)
	}
	select {
	case <-metrics.started:
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe did not register after publication")
	}
	select {
	case frame := <-recorder.frames:
		if got := frame.GetMutation(); got.GetSeq() != 1 || got.GetOp().GetReplicatedPutVertices() == nil {
			t.Fatalf("Subscribe frame after publication = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe did not replay committed Put")
	}
	select {
	case status := <-statusDone:
		if status.err != nil || len(status.response.GetOrigins()) != 1 || status.response.GetOrigins()[0].GetLastSeq() != 1 {
			t.Fatalf("PeerStatus after publication = %+v, %v", status.response, status.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PeerStatus did not complete after publication")
	}
	cancel()
	<-subscribeDone
}

func TestLanternReplicationService_SubscribeWaitsForDispatchedEntryCutWithoutHoldingSend(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	origin := hlc.NodeID{0x05}
	clock := hlc.New(origin, hlc.Options{})
	svc := NewExecutor(cache).WithReplication(log, clock, nil)
	metrics := &replicationSubscribeStartMetrics{started: make(chan struct{})}
	replication := NewReplication(log, cache, clock).WithOriginStates(svc).WithMetrics(metrics)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sendRelease := make(chan struct{})
	defer func() {
		select {
		case <-sendRelease:
		default:
			close(sendRelease)
		}
	}()
	recorder := &replicationSubscribeRecorder{frames: make(chan *pb.SubscribeResponse, 2), entered: make(chan struct{}), release: sendRelease}
	subscribeDone := make(chan error, 1)
	go func() { subscribeDone <- replication.Subscribe(ctx, &pb.SubscribeRequest{FromLocalSeq: 1}, recorder) }()
	select {
	case <-metrics.started:
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe did not register")
	}

	ts := clock.Now()
	mutation := &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: prototime.EncodeHLC(ts), Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: "staged"}}}}
	svc.replicationCutMu.Lock()
	locked := true
	defer func() {
		if locked {
			svc.replicationCutMu.Unlock()
		}
	}()
	if _, err := log.Append(mutation, ts); err != nil {
		t.Fatalf("Append staged entry: %v", err)
	}
	if !svc.origins.Record(origin, 1, ts) {
		t.Fatal("Record staged frontier")
	}
	select {
	case <-recorder.entered:
		t.Fatal("Subscribe exposed a dispatched entry before publication cut")
	case <-time.After(200 * time.Millisecond):
	}
	svc.replicationCutMu.Unlock()
	locked = false
	select {
	case <-recorder.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe did not reach Send after publication cut")
	}

	putDone := make(chan error, 1)
	go func() {
		_, err := svc.PutVertices(context.Background(), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{
			Key: "later", Value: &pb.Vertex_String_{String_: "value"}, Expiration: timestamppb.New(time.Now().Add(time.Minute)),
		}}})
		putDone <- err
	}()
	select {
	case err := <-putDone:
		if err != nil {
			t.Fatalf("PutVertices during slow Send: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("slow Subscribe Send held the publication cut")
	}
	close(sendRelease)
	cancel()
	<-subscribeDone
}

func TestLanternReplicationService_SubscribeReplayOverlapsWritesWithoutGap(t *testing.T) {
	const (
		initial = 16
		appends = 20
	)
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	log := mutationlog.New(mutationlog.Options{Capacity: 64, SubscriberBuffer: 2})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(hlc.NodeID{0x07}, hlc.Options{})
	svc := NewExecutor(cache).WithReplication(log, clock, nil)
	for i := 1; i <= initial; i++ {
		if _, err := svc.PutVertex(context.Background(), &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: fmt.Sprintf("replay-%d", i), Value: &pb.Vertex_String_{String_: "value"}},
		}); err != nil {
			t.Fatalf("initial PutVertex %d: %v", i, err)
		}
	}
	metrics := &replicationSubscribeStartMetrics{started: make(chan struct{})}
	replication := NewReplication(log, cache, clock).WithOriginStates(svc).WithMetrics(metrics)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sendRelease := make(chan struct{})
	defer func() {
		select {
		case <-sendRelease:
		default:
			close(sendRelease)
		}
	}()
	recorder := &replicationSubscribeRecorder{
		frames:  make(chan *pb.SubscribeResponse, initial+appends),
		entered: make(chan struct{}),
		release: sendRelease,
	}
	subscribeDone := make(chan error, 1)
	go func() {
		subscribeDone <- replication.Subscribe(ctx, &pb.SubscribeRequest{FromLocalSeq: 1}, recorder)
	}()
	select {
	case <-metrics.started:
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe did not register")
	}
	select {
	case <-recorder.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe did not reach the first replay frame")
	}

	for i := initial + 1; i <= initial+appends; i++ {
		if _, err := svc.PutVertex(context.Background(), &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: fmt.Sprintf("replay-%d", i), Value: &pb.Vertex_String_{String_: "value"}},
		}); err != nil {
			t.Fatalf("concurrent PutVertex %d: %v", i, err)
		}
	}
	if first, _ := log.FirstSeq(); first != 1 {
		t.Fatalf("retained log first seq = %d, want 1", first)
	}
	close(sendRelease)
	for i := 1; i <= initial+appends; i++ {
		select {
		case frame := <-recorder.frames:
			if mutation := frame.GetMutation(); mutation.GetSeq() != uint64(i) {
				t.Fatalf("replay frame %d = %+v", i, mutation)
			}
		case err := <-subscribeDone:
			t.Fatalf("Subscribe gapped at frame %d while tail was retained: %v", i, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out replaying frame %d", i)
		}
	}
	cancel()
	select {
	case <-subscribeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe did not stop after cancel")
	}
}

func TestLanternReplicationService_SlowLiveSubscriberCanResumeRetainedTail(t *testing.T) {
	dropped := make(chan string, 1)
	log := mutationlog.New(mutationlog.Options{
		Capacity: 16, SubscriberBuffer: 1,
		OnDrop: func(cause string) {
			select {
			case dropped <- cause:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = log.Close() })
	origin := hlc.NodeID{0x48}
	clock := hlc.New(origin, hlc.Options{})
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	svc := NewExecutor(cache).WithReplication(log, clock, nil)
	start := &replicationSubscribeStartMetrics{started: make(chan struct{})}
	rep := NewReplication(log, cache, clock).WithOriginStates(svc).WithMetrics(start)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	sender := &replicationSubscribeRecorder{
		frames: make(chan *pb.SubscribeResponse, 4), entered: make(chan struct{}), release: release,
	}
	done := make(chan error, 1)
	go func() {
		done <- rep.Subscribe(ctx, &pb.SubscribeRequest{FromLocalSeq: 1}, sender)
	}()
	select {
	case <-start.started:
	case <-ctx.Done():
		t.Fatal("Subscribe did not register its live tail")
	}
	write := func(i int) {
		t.Helper()
		if _, err := svc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: fmt.Sprintf("slow-%d", i), Value: &pb.Vertex_String_{String_: "value"},
		}}); err != nil {
			t.Fatalf("PutVertex[%d]: %v", i, err)
		}
	}
	write(1)
	select {
	case <-sender.entered:
	case <-ctx.Done():
		t.Fatal("Subscribe did not block on its first live frame")
	}
	for i := 2; i <= 4; i++ {
		write(i)
	}
	select {
	case cause := <-dropped:
		if cause != mutationlog.DropCauseBufferFull {
			t.Fatalf("drop cause = %s, want buffer_full", cause)
		}
	case <-ctx.Done():
		t.Fatal("slow live subscriber did not overflow")
	}
	close(release)
	select {
	case err := <-done:
		transient, detailErr := replicationstatus.IsTransientGap(err)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || detailErr != nil || !transient {
			t.Fatalf("slow live stream = %v, transient=%t, detailErr=%v", err, transient, detailErr)
		}
	case <-ctx.Done():
		t.Fatal("slow live stream did not terminate")
	}
	if first, ok := log.FirstSeq(); !ok || first != 1 {
		t.Fatalf("retained log first seq = (%d, %t), want 1", first, ok)
	}

	rep.WithMetrics(nil)
	resumed := &replicationSubscribeRecorder{frames: make(chan *pb.SubscribeResponse, 4)}
	resumeCtx, resumeCancel := context.WithCancel(ctx)
	defer resumeCancel()
	resumeDone := make(chan error, 1)
	go func() {
		resumeDone <- rep.Subscribe(resumeCtx, &pb.SubscribeRequest{
			FromSeqPerOrigin: map[string]uint64{hex.EncodeToString(origin[:]): 2},
		}, resumed)
	}()
	for want := uint64(2); want <= 4; want++ {
		select {
		case frame := <-resumed.frames:
			if got := frame.GetMutation().GetSeq(); got != want {
				t.Fatalf("resumed origin seq = %d, want %d", got, want)
			}
		case err := <-resumeDone:
			t.Fatalf("resumed stream ended before seq %d: %v", want, err)
		case <-ctx.Done():
			t.Fatal("resumed stream did not replay retained tail")
		}
	}
	resumeCancel()
	select {
	case <-resumeDone:
	case <-ctx.Done():
		t.Fatal("resumed stream did not stop")
	}
}

func TestLanternReplicationService_CursorCoveredEntriesDoNotOverflowLiveSubscriber(t *testing.T) {
	for _, tc := range []struct {
		name       string
		projection pb.SubscribeProjection
		seq        func(*pb.SubscribeResponse) uint64
	}{
		{
			name: "full", projection: pb.SubscribeProjection_SUBSCRIBE_PROJECTION_FULL_MUTATION,
			seq: func(frame *pb.SubscribeResponse) uint64 { return frame.GetMutation().GetSeq() },
		},
		{
			name: "identity", projection: pb.SubscribeProjection_SUBSCRIBE_PROJECTION_IDENTITY_ONLY,
			seq: func(frame *pb.SubscribeResponse) uint64 { return frame.GetIdentityChunk().GetSeq() },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dropped := make(chan string, 1)
			log := mutationlog.New(mutationlog.Options{
				Capacity: 64, SubscriberBuffer: 1,
				OnDrop: func(cause string) {
					select {
					case dropped <- cause:
					default:
					}
				},
			})
			localID, remoteID := hlc.NodeID{0x48}, hlc.NodeID{0x49}
			clock := hlc.New(localID, hlc.Options{})
			remoteClock := hlc.New(remoteID, hlc.Options{})
			cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			runtime, err := newGraphRuntime(cache, log, clock)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = runtime.Close() })
			primary := runtime.Executor()
			replication := runtime.Replication()
			if err := runtime.CertifyInstallationWithReplicationSendLimit(primary, replication, 0); err != nil {
				t.Fatal(err)
			}
			start := &replicationSubscribeStartMetrics{started: make(chan struct{})}
			replication.WithMetrics(start)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			release := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			sender := &replicationSubscribeRecorder{
				frames: make(chan *pb.SubscribeResponse, 2), entered: make(chan struct{}), release: release,
			}
			done := make(chan error, 1)
			go func() {
				done <- replication.Subscribe(ctx, &pb.SubscribeRequest{
					Projection: tc.projection,
					FromSeqPerOrigin: map[string]uint64{
						hex.EncodeToString(localID[:]):  math.MaxUint64,
						hex.EncodeToString(remoteID[:]): 1,
					},
				}, sender)
			}()
			select {
			case <-start.started:
			case <-ctx.Done():
				t.Fatal("filtered subscriber did not register")
			}
			applyRemote := func(seq uint64) {
				t.Helper()
				stamp := remoteClock.Now()
				if err := primary.ApplyMutation(ctx, &pb.Mutation{
					Origin: remoteID[:], Seq: seq, Hlc: prototime.EncodeHLC(stamp),
					Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
						Vertex: &pb.Vertex{Key: fmt.Sprintf("remote-%d", seq)},
					}}},
				}); err != nil {
					t.Fatalf("ApplyMutation(%d): %v", seq, err)
				}
			}
			applyRemote(1)
			select {
			case <-sender.entered:
			case <-ctx.Done():
				t.Fatal("remote mutation did not block the sender")
			}
			for i := 0; i < 12; i++ {
				if _, err := primary.PutVertex(ctx, &pb.PutVertexRequest{
					Vertex: &pb.Vertex{Key: fmt.Sprintf("covered-%d", i)},
				}); err != nil {
					t.Fatalf("covered PutVertex(%d): %v", i, err)
				}
			}
			applyRemote(2)
			close(release)
			for want := uint64(1); want <= 2; want++ {
				select {
				case frame := <-sender.frames:
					if got := tc.seq(frame); got != want {
						t.Fatalf("remote seq = %d, want %d", got, want)
					}
				case err := <-done:
					t.Fatalf("filtered stream ended before remote seq %d: %v", want, err)
				case <-ctx.Done():
					t.Fatal("filtered stream did not deliver remote mutation")
				}
			}
			select {
			case cause := <-dropped:
				t.Fatalf("covered mutations overflowed live buffer: %s", cause)
			default:
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("filtered subscriber did not stop")
			}
		})
	}
}

func TestLanternReplicationService_CursorEntryFilterFailsClosed(t *testing.T) {
	origin, other := hlc.NodeID{0x48}, hlc.NodeID{0x49}
	cursor := map[string]uint64{hex.EncodeToString(origin[:]): math.MaxUint64}
	svc := &Replication{frames: &certifiedReplicationFrames{}}
	filter := svc.cursorEntryFilter(cursor)
	if filter == nil {
		t.Fatal("certified graph-only cursor did not install an early filter")
	}
	regular := &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: "included"},
	}}}
	for _, tc := range []struct {
		name     string
		mutation *pb.Mutation
		keep     bool
	}{
		{"covered", &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: &pb.HLCTimestamp{NodeId: origin[:]}, Op: regular}, false},
		{"cursor boundary", &pb.Mutation{Origin: origin[:], Seq: math.MaxUint64, Hlc: &pb.HLCTimestamp{NodeId: origin[:]}, Op: regular}, true},
		{"missing operation", &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: &pb.HLCTimestamp{NodeId: origin[:]}}, true},
		{"empty operation", &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: &pb.HLCTimestamp{NodeId: origin[:]}, Op: &pb.MutationOp{}}, true},
		{"mismatched stamp", &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: &pb.HLCTimestamp{NodeId: other[:]}, Op: regular}, true},
		{"receipt envelope", &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: &pb.HLCTimestamp{NodeId: origin[:]},
			Op: &pb.MutationOp{Op: &pb.MutationOp_ReplicatedReceiptEdgeAdd{}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := filter(mutationlog.Entry{Op: tc.mutation}); got != tc.keep {
				t.Fatalf("early filter kept entry = %t, want %t", got, tc.keep)
			}
		})
	}
	svc.receiptSnapshotRequired = true
	if svc.cursorEntryFilter(cursor) != nil {
		t.Fatal("receipt-WAL stream installed an unproven early filter")
	}
	svc.receiptSnapshotRequired = false
	svc.frames = nil
	if svc.cursorEntryFilter(cursor) != nil {
		t.Fatal("uncertified stream installed an unproven early filter")
	}
}

func TestLanternReplicationService_SubscribeAndPeerStatusRejectSnapshotFault(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(hlc.NodeID{0x06}, hlc.Options{})
	svc := NewExecutor(cache).WithReplication(log, clock, nil)
	replication := NewReplication(log, cache, clock).WithOriginStates(svc)
	finish, err := svc.BeginSnapshotInstall()
	if err != nil {
		t.Fatalf("BeginSnapshotInstall: %v", err)
	}
	finished := false
	defer func() {
		if !finished {
			finish(false)
		}
	}()
	recorder := &replicationSubscribeRecorder{frames: make(chan *pb.SubscribeResponse, 1)}
	if err := replication.Subscribe(context.Background(), &pb.SubscribeRequest{}, recorder); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Subscribe during Snapshot install = %v, want FailedPrecondition", err)
	} else if transient, detailErr := replicationstatus.IsTransientGap(err); detailErr != nil || !transient {
		t.Fatalf("Subscribe publication fault = %v, transient=%t, detailErr=%v", err, transient, detailErr)
	}
	if len(recorder.frames) != 0 {
		t.Fatal("Subscribe sent a frame during Snapshot install")
	}
	if _, err := replication.PeerStatus(context.Background(), &pb.PeerStatusRequest{}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("PeerStatus during Snapshot install = %v, want FailedPrecondition", err)
	}
	finish(true)
	finished = true
	if _, err := replication.PeerStatus(context.Background(), &pb.PeerStatusRequest{}); err != nil {
		t.Fatalf("PeerStatus after verified Snapshot install: %v", err)
	}
}

func (s *replicationSnapshotCounter) Send(frame *pb.SnapshotResponse) error {
	s.frames++
	s.bytes += proto.Size(frame)
	return nil
}

func TestLanternReplicationService_ReceiptSnapshotProducerUsesOneAtomicSourceCut(t *testing.T) {
	f := newReceiptEdgeDeleteFixture(t, nil)
	f.cache.AddEdgeWithExpiration("tail", "head", 1, time.Now().Add(time.Hour))
	call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
	if _, err := f.coordinator.commitEdgeDelete(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	source, err := f.service.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	policy := mutationreceipt.Config{
		Epoch: f.epoch, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20,
	}
	calls := 0
	baseCapture := source.capture
	source.capture = func(ctx context.Context, got mutationreceipt.Config) (ReceiptWholeStateCapture, error) {
		calls++
		return baseCapture(ctx, got)
	}
	if err := f.replication.ConfigureReceiptSnapshot(source, policy); err != nil {
		t.Fatal(err)
	}

	recorder := &replicationSnapshotRecorder{}
	if err := f.replication.Snapshot(context.Background(), &pb.SnapshotRequest{
		RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
	}, recorder); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("receipt Snapshot source calls = %d, want 1", calls)
	}
	if err := validateReceiptSnapshotFrames(recorder.frames, policy, mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch: policy.Epoch,
		MaxEntries:  policy.MaxEntries,
		MaxBytes:    policy.MaxBytes,
	}); err != nil {
		t.Fatalf("producer emitted invalid receipt Snapshot: %v", err)
	}
	header := recorder.frames[0].GetHeader()
	footer := recorder.frames[len(recorder.frames)-1].GetFooter()
	if header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		header.GetCutoffLocalSeq() != 1 ||
		len(header.GetReceiptMetadata().GetActivePolicy().GetDeploymentEpoch()) != 16 ||
		len(header.GetReceiptMetadata().GetActivePolicy().GetFingerprint()) != 32 ||
		header.GetReceiptMetadata().GetActivePolicy().GetRetentionMs() != uint64(time.Hour/time.Millisecond) ||
		header.GetReceiptMetadata().GetActivePolicy().GetMaxEntries() != 32 ||
		header.GetReceiptMetadata().GetActivePolicy().GetMaxBytes() != 1<<20 ||
		len(header.GetReceiptMetadata().GetOriginCutoffs()) != 1 ||
		footer.GetActiveReceiptCount() != 1 || footer.GetOriginCount() != 1 {
		t.Fatalf("receipt Snapshot metadata/footer = %+v / %+v", header, footer)
	}
	var receipt *pb.SnapshotReceipt
	var liveEdge, tombstone bool
	for _, frame := range recorder.frames {
		switch {
		case frame.GetReceipt() != nil:
			receipt = frame.GetReceipt()
		case frame.GetEdge() != nil && frame.GetEdge().GetTail() == "tail" && frame.GetEdge().GetHead() == "head":
			liveEdge = true
		case frame.GetEdgeTombstone() != nil &&
			frame.GetEdgeTombstone().GetTail() == "tail" && frame.GetEdgeTombstone().GetHead() == "head":
			tombstone = true
		}
	}
	if receipt == nil ||
		receipt.GetKind() != pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE ||
		!bytes.Equal(receipt.GetOriginalResult(), []byte{1}) ||
		receipt.GetContribution() != nil || liveEdge || !tombstone {
		t.Fatalf("receipt/graph atomic cut = receipt %+v, live=%v tombstone=%v", receipt, liveEdge, tombstone)
	}
	status, err := f.replication.PeerStatus(context.Background(), &pb.PeerStatusRequest{})
	if err != nil || status.GetRequiredSnapshotFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		t.Fatalf("receipt PeerStatus = %+v, %v", status, err)
	}

	graphOnly := &replicationSnapshotRecorder{}
	graphRequest := &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	if err := f.replication.Snapshot(context.Background(), graphRequest, graphOnly); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("receipt producer accepted graph-only format: %v", err)
	}
	if len(graphOnly.frames) != 0 || calls != 1 {
		t.Fatalf("graph-only downgrade emitted frames or sampled source: frames=%d calls=%d", len(graphOnly.frames), calls)
	}
	for _, format := range []pb.SnapshotFormat{pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED, pb.SnapshotFormat(2), pb.SnapshotFormat(99)} {
		unknown := &replicationSnapshotRecorder{}
		if err := f.replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: format}, unknown); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("unknown receipt Snapshot format %d = %v, want InvalidArgument", format, err)
		}
		if len(unknown.frames) != 0 || calls != 1 {
			t.Fatalf("unknown format %d emitted frames or sampled source: frames=%d calls=%d", format, len(unknown.frames), calls)
		}
	}
}

func TestLanternReplicationService_ReceiptSnapshotConfigurationFailsClosed(t *testing.T) {
	valid := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x71}, Retention: time.Hour,
		MaxEntries: 8, MaxBytes: 1 << 20,
	}
	assertFailedClosed := func(t *testing.T, replication *Replication) {
		t.Helper()
		for _, format := range []pb.SnapshotFormat{
			pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED,
			pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
			pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		} {
			recorder := &replicationSnapshotRecorder{}
			err := replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: format}, recorder)
			want := connect.CodeFailedPrecondition
			if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED {
				want = connect.CodeInvalidArgument
			}
			if connect.CodeOf(err) != want || len(recorder.frames) != 0 {
				t.Fatalf("failed config format %v = %v, frames=%d", format, err, len(recorder.frames))
			}
		}
	}

	t.Run("nil source", func(t *testing.T) {
		cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
		replication := NewReplication(nil, cache, hlc.New(hlc.NodeID{0x72}, hlc.Options{}))
		if err := replication.ConfigureReceiptSnapshot(nil, valid); err == nil {
			t.Fatal("nil receipt Snapshot source succeeded")
		}
		assertFailedClosed(t, replication)
	})

	t.Run("invalid policy", func(t *testing.T) {
		f := newReceiptEdgeDeleteFixture(t, nil)
		source, err := f.service.ReceiptWholeStateSource()
		if err != nil {
			t.Fatal(err)
		}
		if err := f.replication.ConfigureReceiptSnapshot(source, mutationreceipt.Config{}); err == nil {
			t.Fatal("invalid receipt Snapshot policy succeeded")
		}
		assertFailedClosed(t, f.replication)
	})

	t.Run("different primary", func(t *testing.T) {
		f := newReceiptEdgeDeleteFixture(t, nil)
		other := NewExecutor(f.cache).
			WithReplication(f.service.log, f.service.clock, nil).
			WithTombstoneTTL(time.Hour)
		if err := other.BindReceiptStore(f.coordinator.store); err != nil {
			t.Fatal(err)
		}
		source, err := other.ReceiptWholeStateSource()
		if err != nil {
			t.Fatal(err)
		}
		policy := mutationreceipt.Config{
			Epoch: f.epoch, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20,
		}
		if err := f.replication.ConfigureReceiptSnapshot(source, policy); err == nil {
			t.Fatal("receipt Snapshot source from a different primary succeeded")
		}
		assertFailedClosed(t, f.replication)
	})

	t.Run("different runtime", func(t *testing.T) {
		f := newReceiptEdgeDeleteFixture(t, nil)
		source, err := f.service.ReceiptWholeStateSource()
		if err != nil {
			t.Fatal(err)
		}
		f.replication.runtime = &ServingRuntime{}
		policy := mutationreceipt.Config{
			Epoch: f.epoch, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20,
		}
		if err := f.replication.ConfigureReceiptSnapshot(source, policy); err == nil {
			t.Fatal("receipt Snapshot source from a different runtime succeeded")
		}
		assertFailedClosed(t, f.replication)
	})
}

func TestLanternReplicationService_ReceiptSnapshotRejectsMalformedCutBeforeHeader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*ReceiptWholeStateCapture)
	}{
		{"receipt footer count", func(capture *ReceiptWholeStateCapture) {
			capture.Graph[len(capture.Graph)-1].GetFooter().ActiveReceiptCount = 1
		}},
		{"invalid graph payload", func(capture *ReceiptWholeStateCapture) {
			capture.Graph[len(capture.Graph)-1].GetFooter().VertexCount = 1
			capture.Graph = insertReceiptSnapshotFrames(
				capture.Graph,
				len(capture.Graph)-1,
				&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Vertex{
					Vertex: &pb.SnapshotVertex{},
				}},
			)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReceiptEdgeDeleteFixture(t, nil)
			source, err := f.service.ReceiptWholeStateSource()
			if err != nil {
				t.Fatal(err)
			}
			policy := mutationreceipt.Config{
				Epoch: f.epoch, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20,
			}
			baseCapture := source.capture
			source.capture = func(ctx context.Context, got mutationreceipt.Config) (ReceiptWholeStateCapture, error) {
				capture, err := baseCapture(ctx, got)
				if err == nil {
					tc.mutate(&capture)
				}
				return capture, err
			}
			if err := f.replication.ConfigureReceiptSnapshot(source, policy); err != nil {
				t.Fatal(err)
			}
			recorder := &replicationSnapshotRecorder{}
			err = f.replication.Snapshot(context.Background(), &pb.SnapshotRequest{
				RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			}, recorder)
			if connect.CodeOf(err) != connect.CodeFailedPrecondition || len(recorder.frames) != 0 {
				t.Fatalf("malformed cut = %v, frames=%d", err, len(recorder.frames))
			}
		})
	}
}

type refusedCompatibilitySnapshot struct {
	*graphcache.GraphCache[string, *pb.Vertex]
}

func (refusedCompatibilitySnapshot) SnapshotReplicationContext(context.Context) (graphcache.ReplicationSnapshot[string, *pb.Vertex], error) {
	return graphcache.ReplicationSnapshot[string, *pb.Vertex]{}, graphcache.ErrSnapshotRequiresStoredRows
}

func TestLanternReplicationService_SnapshotRefusesUnavailableStoredFloorsBeforeSending(t *testing.T) {
	backend := refusedCompatibilitySnapshot{GraphCache: graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)}
	replication := NewReplication(nil, backend, nil)
	frames := &replicationSnapshotRecorder{}
	err := replication.Snapshot(t.Context(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, frames)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !errors.Is(err, graphcache.ErrSnapshotRequiresStoredRows) || len(frames.frames) != 0 {
		t.Fatalf("optional Snapshot returned %d frames and %v", len(frames.frames), err)
	}
}

func TestLanternReplicationService_SnapshotCanonicalizesImplicitVertices(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	expiration := time.Now().Add(time.Hour).Round(0)
	ts := hlc.Timestamp{WallNs: 10, NodeID: hlc.NodeID{0x01}}
	if !cache.PutEdgeWithExpirationHLC("implicit-tail", "implicit-head", 2, expiration, ts) {
		t.Fatal("PutEdgeWithExpirationHLC rejected seed edge")
	}
	replication := NewReplication(nil, cache, hlc.New(hlc.NodeID{0x02}, hlc.Options{}))
	recorder := &replicationSnapshotRecorder{}
	if err := replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, recorder); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	vertices := make(map[string]*pb.Vertex)
	var edges int
	for _, frame := range recorder.frames {
		switch entry := frame.GetEntry().(type) {
		case *pb.SnapshotResponse_Vertex:
			if entry.Vertex == nil || entry.Vertex.GetVertex() == nil {
				t.Fatalf("Snapshot emitted nil vertex payload: %+v", entry.Vertex)
			}
			vertex := entry.Vertex.GetVertex()
			vertices[vertex.GetKey()] = vertex
		case *pb.SnapshotResponse_Edge:
			edges++
		}
	}
	for _, key := range []string{"implicit-tail", "implicit-head"} {
		vertex := vertices[key]
		if vertex == nil {
			t.Fatalf("Snapshot omitted implicit endpoint %q", key)
		}
		if !vertex.GetNil() {
			t.Fatalf("implicit endpoint %q value = %T, want Vertex.nil", key, vertex.GetValue())
		}
		if got := vertex.GetExpiration().AsTime(); !got.Equal(expiration) {
			t.Fatalf("implicit endpoint %q expiration = %v, want %v", key, got, expiration)
		}
	}
	if edges != 1 {
		t.Fatalf("Snapshot edge frames = %d, want 1", edges)
	}
}

func TestLanternReplicationService_GraphSnapshotDetachesVerticesBeforeSend(t *testing.T) {
	fb := newFakeBackend()
	source := &pb.Vertex{Key: "kept", Value: &pb.Vertex_String_{String_: "before"}}
	fb.vertices["kept"] = source
	svc := NewExecutor(fb)
	replication := NewReplication(nil, fb, hlc.New(hlc.NodeID{0x02}, hlc.Options{})).WithOriginStates(svc)
	sender := &replicationSnapshotRecorder{onSend: func(frame *pb.SnapshotResponse) error {
		if frame.GetHeader() != nil {
			finish := beginSnapshotInstallDuringSend(t, svc)
			defer finish(false)
			source.Value = &pb.Vertex_String_{String_: "during-replay"}
		}
		return nil
	}}
	if err := replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, sender); err != nil {
		t.Fatal(err)
	}
	var seen int
	for _, frame := range sender.frames {
		if vertex := frame.GetVertex(); vertex != nil {
			seen++
			if got := vertex.GetVertex().GetString_(); got != "before" {
				t.Fatalf("off-lock replication frame retained a mutable cache vertex: %q", got)
			}
		}
	}
	if seen != 1 {
		t.Fatalf("replication Snapshot emitted %d vertex frames, want 1", seen)
	}
}

func TestLanternReplicationService_SnapshotCutWaitsForRemoteDeleteCommit(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	backend := &blockedDeleteSnapshotBackend{Backend: cache, cache: cache, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-backend.release:
		default:
			close(backend.release)
		}
	})
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(hlc.NodeID{0x02}, hlc.Options{})
	svc := NewExecutor(backend).WithReplication(log, clock, nil).WithTombstoneTTL(time.Hour)
	replication := NewReplication(log, backend, clock).WithOriginStates(svc)
	origin := hlc.NodeID{0x01}
	deadline := time.Now().Add(time.Hour)
	mutation := &pb.Mutation{
		Origin: origin[:], Seq: 1,
		Hlc:                 &pb.HLCTimestamp{WallNs: time.Now().UnixNano(), NodeId: origin[:]},
		Op:                  &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: "victim"}}},
		TombstoneExpiration: timestamppb.New(deadline),
	}
	applyDone := make(chan error, 1)
	go func() { applyDone <- svc.ApplyMutation(context.Background(), mutation) }()
	select {
	case <-backend.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("remote Delete did not reach the backend")
	}

	recorder := &replicationSnapshotRecorder{}
	snapshotDone := make(chan error, 1)
	go func() {
		snapshotDone <- replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, recorder)
	}()
	var snapshotErr error
	snapshotCompleted := false
	select {
	case snapshotErr = <-snapshotDone:
		snapshotCompleted = true
		// A premature Snapshot is inspected below after unblocking ApplyMutation.
	case <-time.After(200 * time.Millisecond):
	}
	close(backend.release)
	if err := <-applyDone; err != nil {
		t.Fatalf("ApplyMutation: %v", err)
	}
	if !snapshotCompleted {
		snapshotErr = <-snapshotDone
	}
	if snapshotErr != nil {
		t.Fatalf("Snapshot: %v", snapshotErr)
	}
	var cutoff, tombstones uint64
	for _, frame := range recorder.frames {
		switch e := frame.GetEntry().(type) {
		case *pb.SnapshotResponse_Header:
			cutoff = e.Header.GetCutoffSeqPerOrigin()[fmt.Sprintf("%x", origin[:])]
		case *pb.SnapshotResponse_VertexTombstone:
			if e.VertexTombstone.GetKey() == "victim" {
				tombstones++
			}
		}
	}
	if cutoff != 1 || tombstones != 1 {
		t.Fatalf("Snapshot cut included Delete seq=%d but carried %d tombstones", cutoff, tombstones)
	}
}

func TestLanternReplicationService_SnapshotCutWaitsForLocalAddCommit(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	backend := &blockedAddSnapshotBackend{Backend: cache, cache: cache, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-backend.release:
		default:
			close(backend.release)
		}
	})
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	origin := hlc.NodeID{0x03}
	clock := hlc.New(origin, hlc.Options{})
	svc := NewExecutor(backend).WithReplication(log, clock, nil)
	replication := NewReplication(log, backend, clock).WithOriginStates(svc)
	addDone := make(chan error, 1)
	go func() {
		_, err := svc.AddEdges(context.Background(), &pb.AddEdgesRequest{Edges: []*pb.Edge{{
			Tail: "tail", Head: "head", Weight: 1,
			Expiration: timestamppb.New(time.Now().Add(time.Hour)),
		}}})
		addDone <- err
	}()
	select {
	case <-backend.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("local Add did not reach the backend")
	}
	recorder := &replicationSnapshotRecorder{}
	snapshotDone := make(chan error, 1)
	go func() {
		snapshotDone <- replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, recorder)
	}()
	var snapshotErr error
	snapshotCompleted := false
	select {
	case snapshotErr = <-snapshotDone:
		snapshotCompleted = true
	case <-time.After(200 * time.Millisecond):
	}
	close(backend.release)
	if err := <-addDone; err != nil {
		t.Fatalf("AddEdges: %v", err)
	}
	if !snapshotCompleted {
		snapshotErr = <-snapshotDone
	}
	if snapshotErr != nil {
		t.Fatalf("Snapshot: %v", snapshotErr)
	}
	var cutoff, edges uint64
	for _, frame := range recorder.frames {
		switch e := frame.GetEntry().(type) {
		case *pb.SnapshotResponse_Header:
			cutoff = e.Header.GetCutoffSeqPerOrigin()[fmt.Sprintf("%x", origin[:])]
		case *pb.SnapshotResponse_Edge:
			if e.Edge.GetTail() == "tail" && e.Edge.GetHead() == "head" {
				edges++
			}
		}
	}
	if cutoff != 1 || edges != 1 {
		t.Fatalf("Snapshot cut included Add seq=%d but carried %d edges", cutoff, edges)
	}
}

func TestLanternReplicationService_SnapshotCutWaitsForLocalPutPublication(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	backend := &blockedLocalPutSnapshotBackend{Backend: cache, cache: cache, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-backend.release:
		default:
			close(backend.release)
		}
	})
	log := mutationlog.New(mutationlog.Options{Capacity: 8, SubscriberBuffer: 8})
	t.Cleanup(func() { _ = log.Close() })
	origin := hlc.NodeID{0x04}
	clock := hlc.New(origin, hlc.Options{})
	svc := NewExecutor(backend).WithReplication(log, clock, nil)
	replication := NewReplication(log, backend, clock).WithOriginStates(svc)
	putDone := make(chan error, 1)
	go func() {
		_, err := svc.PutVertices(context.Background(), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{
			Key: "local-put", Value: &pb.Vertex_String_{String_: "committed"}, Expiration: timestamppb.New(time.Now().Add(time.Minute)),
		}}})
		putDone <- err
	}()
	select {
	case <-backend.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("local Put did not reach the backend")
	}
	recorder := &replicationSnapshotRecorder{}
	snapshotDone := make(chan error, 1)
	go func() {
		snapshotDone <- replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, recorder)
	}()
	select {
	case err := <-snapshotDone:
		t.Fatalf("Snapshot crossed an in-progress local Put: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(backend.release)
	if err := <-putDone; err != nil {
		t.Fatalf("PutVertices: %v", err)
	}
	if err := <-snapshotDone; err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var cutoff uint64
	var live *pb.Vertex
	for _, frame := range recorder.frames {
		switch entry := frame.GetEntry().(type) {
		case *pb.SnapshotResponse_Header:
			cutoff = entry.Header.GetCutoffSeqPerOrigin()[fmt.Sprintf("%x", origin[:])]
		case *pb.SnapshotResponse_Vertex:
			if entry.Vertex.GetVertex().GetKey() == "local-put" {
				live = entry.Vertex.GetVertex()
			}
		}
	}
	if cutoff != 1 || live.GetString_() != "committed" {
		t.Fatalf("Snapshot cut = %d and local vertex = %v, want seq 1 and committed", cutoff, live)
	}
}

// BenchmarkLanternReplicationService_SnapshotPutEdges is the focused local
// counterpart to broad_mutate: it materializes the same bounded 2,000-edge
// Put-only working set with implicit endpoints and drains a full replication
// Snapshot without retaining response frames.
func BenchmarkLanternReplicationService_SnapshotPutEdges(b *testing.B) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	items := make([]graphcache.EdgeItem[string], 2000)
	for i := range items {
		items[i] = graphcache.EdgeItem[string]{
			Tail: fmt.Sprintf("m-%d", i), Head: "m-h", Weight: 1,
		}
	}
	cache.PutEdgesWithExpirationHLC(items, hlc.Timestamp{WallNs: 10, NodeID: hlc.NodeID{0x01}})
	replication := NewReplication(nil, cache, hlc.New(hlc.NodeID{0x02}, hlc.Options{}))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		counter := &replicationSnapshotCounter{}
		if err := replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, counter); err != nil {
			b.Fatal(err)
		}
		if counter.frames == 0 {
			b.Fatal("Snapshot emitted no frames")
		}
		b.ReportMetric(float64(counter.bytes), "wire-bytes/op")
	}
}

// BenchmarkLanternReplicationService_SnapshotWithTombstones keeps the same
// 2,000-live-edge working set as SnapshotPutEdges and adds 2,000 retained
// Delete vertices plus 2,000 Delete edges. The paired benchmarks expose the
// extra materialization/encoding cost and exact protobuf payload size.
func BenchmarkLanternReplicationService_SnapshotWithTombstones(b *testing.B) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	items := make([]graphcache.EdgeItem[string], 2000)
	deletedVertices := make([]string, 2000)
	deletedEdges := make([]graphcache.EdgeKey[string], 2000)
	for i := range items {
		items[i] = graphcache.EdgeItem[string]{Tail: fmt.Sprintf("m-%d", i), Head: "m-h", Weight: 1}
		deletedVertices[i] = fmt.Sprintf("deleted-v-%d", i)
		deletedEdges[i] = graphcache.EdgeKey[string]{Tail: fmt.Sprintf("deleted-tail-%d", i), Head: "deleted-head"}
	}
	ts := hlc.Timestamp{WallNs: 10, NodeID: hlc.NodeID{0x01}}
	cache.PutEdgesWithExpirationHLC(items, ts)
	deadline := time.Now().Add(time.Hour)
	cache.DeleteVerticesHLC(deletedVertices, ts, deadline)
	cache.DeleteEdgesHLC(deletedEdges, ts, deadline)
	replication := NewReplication(nil, cache, hlc.New(hlc.NodeID{0x02}, hlc.Options{}))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		counter := &replicationSnapshotCounter{}
		if err := replication.Snapshot(context.Background(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, counter); err != nil {
			b.Fatal(err)
		}
		if counter.frames != 10003 { // header/footer + 2001 vertices + 2000 edges + 2000 barriers + 4000 tombstones
			b.Fatalf("Snapshot emitted %d frames", counter.frames)
		}
		b.ReportMetric(float64(counter.bytes), "wire-bytes/op")
	}
}
