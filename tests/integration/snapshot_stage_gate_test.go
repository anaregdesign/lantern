package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/proto"
)

type snapshotStageGateApply struct {
	*service.LanternService
	begins, marks, mutations   atomic.Int32
	finishes, verifiedFinishes atomic.Int32
	beforeCheckedBegin         func()
	beforeCheckedFinish        func()
}

func (a *snapshotStageGateApply) BeginSnapshotInstall() (func(bool), error) {
	a.begins.Add(1)
	return a.LanternService.BeginSnapshotInstall()
}

func (a *snapshotStageGateApply) BeginSnapshotInstallChecked(ctx context.Context, check func() error) (func(bool) error, error) {
	a.begins.Add(1)
	if a.beforeCheckedBegin != nil {
		a.beforeCheckedBegin()
	}
	finish, err := a.LanternService.BeginSnapshotInstallChecked(ctx, check)
	if err != nil {
		return nil, err
	}
	return func(verified bool) error {
		if verified && a.beforeCheckedFinish != nil {
			a.beforeCheckedFinish()
		}
		err := finish(verified)
		a.finishes.Add(1)
		if verified && err == nil {
			a.verifiedFinishes.Add(1)
		}
		return err
	}, nil
}

func (a *snapshotStageGateApply) ApplySnapshotWatermarks(cut map[string]uint64, ts hlc.Timestamp) error {
	a.marks.Add(1)
	return a.LanternService.ApplySnapshotWatermarks(cut, ts)
}

func (a *snapshotStageGateApply) ApplyMutation(ctx context.Context, mutation *pb.Mutation) error {
	a.mutations.Add(1)
	return a.LanternService.ApplyMutation(ctx, mutation)
}

type snapshotStageGateGraph struct {
	*graphcache.GraphCache[string, *pb.Vertex]
	indexBegins, indexFinishes atomic.Int32
}

func (g *snapshotStageGateGraph) BeginSearchIndexRecovery() {
	g.indexBegins.Add(1)
	g.GraphCache.BeginSearchIndexRecovery()
}

func (g *snapshotStageGateGraph) CompleteSearchIndexRecovery() error {
	g.indexFinishes.Add(1)
	return g.GraphCache.CompleteSearchIndexRecovery()
}

type snapshotStageGateResult struct {
	err, contextErr, terminal error
	header                    *pb.SnapshotHeader
	footer                    *pb.SnapshotFooter
	vertices                  int
	transportBytes            uint64
	completeEOF               bool
}

type snapshotStageGateInstaller struct {
	replication.SnapshotInstaller
	limits          replication.SnapshotTransportLimits
	onInstallEntry  func()
	afterEOF        func()
	onInstallReturn func()
	stop            context.CancelFunc
	headers         chan struct{}
	results         chan snapshotStageGateResult
}

func (i *snapshotStageGateInstaller) SnapshotTransportLimits() replication.SnapshotTransportLimits {
	return i.limits
}

func (i *snapshotStageGateInstaller) Install(ctx context.Context, stream replication.SnapshotStream) (replication.SnapshotInstallResult, error) {
	if i.onInstallEntry != nil {
		i.onInstallEntry()
	}
	observed := &snapshotStageGateStream{SnapshotStream: stream, afterEOF: i.afterEOF, headers: i.headers}
	result, err := i.SnapshotInstaller.Install(ctx, observed)
	observed.result.err, observed.result.contextErr = err, ctx.Err()
	if i.onInstallReturn != nil {
		i.onInstallReturn()
	}
	// Stop after this one attempt, without renewing its context or opening a
	// second Snapshot whose admission could hide the first request's expiry.
	i.stop()
	i.results <- observed.result
	return result, err
}

type snapshotStageGateStream struct {
	replication.SnapshotStream
	afterEOF func()
	headers  chan<- struct{}
	result   snapshotStageGateResult
}

func (s *snapshotStageGateStream) Receive() bool {
	if !s.SnapshotStream.Receive() {
		s.result.terminal = s.Err()
		if s.result.terminal == nil || errors.Is(s.result.terminal, io.EOF) {
			s.result.completeEOF = true
			if s.afterEOF != nil {
				s.afterEOF()
			}
		}
		return false
	}
	frame := s.Msg()
	s.result.transportBytes += uint64(proto.Size(frame))
	switch {
	case frame.GetHeader() != nil:
		s.result.header = proto.Clone(frame.GetHeader()).(*pb.SnapshotHeader)
		s.headers <- struct{}{}
	case frame.GetFooter() != nil:
		s.result.footer = proto.Clone(frame.GetFooter()).(*pb.SnapshotFooter)
	case frame.GetVertex() != nil:
		s.result.vertices++
	}
	return true
}

type snapshotStageGatePeer struct {
	graphv1connect.LanternReplicationServiceHandler
	source             *service.LanternReplicationService
	block              bool
	held               chan struct{}
	stopped            chan error
	snapshots, dropped atomic.Int32
}

func (p *snapshotStageGatePeer) Snapshot(ctx context.Context, request *connect.Request[pb.SnapshotRequest], stream *connect.ServerStream[pb.SnapshotResponse]) error {
	p.snapshots.Add(1)
	ctx = service.WithReplicationTailMetadata(ctx, request.Header().Values(service.SnapshotTailHeader), stream.ResponseHeader())
	err := p.source.Snapshot(ctx, request.Msg, snapshotStageGateSender{ctx: ctx, stream: stream, peer: p})
	select {
	case p.stopped <- err:
	default:
		p.dropped.Add(1)
	}
	return err
}

// This terminal stream proves only that an existing disk owner can be
// reacquired. It carries no native admission and never supplies a live image.
type snapshotStageGateTerminalStream struct {
	err      error
	receives int
}

func (s *snapshotStageGateTerminalStream) Receive() bool {
	s.receives++
	return false
}
func (*snapshotStageGateTerminalStream) Msg() *pb.SnapshotResponse { return nil }
func (s *snapshotStageGateTerminalStream) Err() error              { return s.err }

type snapshotStageGateSender struct {
	ctx    context.Context
	stream *connect.ServerStream[pb.SnapshotResponse]
	peer   *snapshotStageGatePeer
}

func (s snapshotStageGateSender) Send(frame *pb.SnapshotResponse) error {
	if err := s.stream.Send(frame); err != nil {
		return err
	}
	if s.peer.block && frame.GetHeader() != nil {
		select {
		case s.peer.held <- struct{}{}:
		default:
			s.peer.dropped.Add(1)
		}
		<-s.ctx.Done()
		return s.ctx.Err()
	}
	return nil
}

// These controlled observations exercise real signed membership, workload TLS,
// response admission, Snapshot framing and the staged installer together. They
// are mechanism tests, not configured-source or sustained-load qualification.
func TestSnapshotStageNativeAdmissionAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		expireEOF    bool
		expireBegin  bool
		expireFinish bool
		priorFault   bool
	}{
		{name: "original admission expires after complete wire EOF", expireEOF: true},
		{name: "checked service entry rejects expired original admission", expireBegin: true},
		{name: "checked service finish refuses expired original admission", expireFinish: true},
		{name: "cancel while native body is blocked"},
		{name: "cancel preserves a preexisting repair fault", priorFault: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expire := tc.expireEOF || tc.expireBegin || tc.expireFinish
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			runCtx, stop := context.WithCancel(ctx)
			defer stop()
			var clockMu sync.Mutex
			low := time.Now().UTC().Add(2 * time.Second)
			high, elapsed, owner := low, time.Duration(0), new(byte)
			bounds := func() (time.Time, time.Time, error) {
				clockMu.Lock()
				defer clockMu.Unlock()
				return low, high, nil
			}
			observe := func() (provider.PeerTimeObservation, error) {
				clockMu.Lock()
				defer clockMu.Unlock()
				return peerWireObservation{owner, low, high, elapsed}, nil
			}
			var graphs [2]*graphcache.GraphCache[string, *pb.Vertex]
			var peer *snapshotStageGatePeer
			fixture := newPeerSecurityFixture(t, peerSecurityOptions{
				Now:        func() time.Time { _, current, _ := bounds(); return current },
				TimeBounds: bounds, Time: observe, IssuedBefore: time.Minute,
				LogOptions: func(int) mutationlog.Options { return mutationlog.Options{Capacity: 4} },
				Mount: func(f *peerSecurityFixture, index int, runtime *service.ServingRuntime, mux *http.ServeMux) {
					graphs[index] = runtime.GraphCache()
					if index != 0 {
						return
					}
					source := runtime.Replication()
					t.Cleanup(source.CloseSnapshotTails)
					peer = &snapshotStageGatePeer{
						LanternReplicationServiceHandler: service.NewLanternReplicationServiceConnectHandler(source),
						source:                           source, block: !expire, held: make(chan struct{}, 1), stopped: make(chan error, 1),
					}
					_, handler := graphv1connect.NewLanternReplicationServiceHandler(peer)
					for _, method := range []string{"PeerStatus", "Snapshot", "Subscribe"} {
						mux.Handle("/graph.v1.LanternReplicationService/"+method, handler)
					}
				},
			})
			put := func(node int, key string) {
				t.Helper()
				if _, err := fixture.primary[node].PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: key, Value: &pb.Vertex_String_{String_: "value"},
				}}); err != nil {
					t.Fatal(err)
				}
			}
			for sequence := range 8 {
				put(0, fmt.Sprintf("data:stage-source-%d", sequence))
			}
			put(1, "data:stage-resident")
			if first, ok := fixture.firstSeq(0); !ok || first != 5 {
				t.Fatalf("source retained first=%d present=%t, want an actual initial gap", first, ok)
			}
			if tc.priorFault {
				finish, err := fixture.primary[1].BeginSnapshotInstall()
				if err != nil {
					t.Fatal(err)
				}
				finish(false)
			}
			beforeGraph := graphs[1].SnapshotReplication()
			beforeResume := requireOriginResumeCursor(t, fixture.primary[1])
			// The selected state digest includes the durable Origin rows
			// and their HLCs even while public graph reads are fenced.
			selectedDigest := func() [32]byte {
				t.Helper()
				view, err := fixture.data[1].GraphStore().Read()
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := view.Close(); err != nil {
						t.Error(err)
					}
				}()
				digest, err := graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
				if err != nil {
					t.Fatal(err)
				}
				return digest
			}
			beforeDigest := selectedDigest()
			beforeSeq, beforeHasSeq := fixture.lastSeq(1)
			apply := &snapshotStageGateApply{LanternService: fixture.primary[1]}
			graph := &snapshotStageGateGraph{GraphCache: graphs[1]}
			spool := graphSnapshotSpoolConfig(t)
			delegate := replication.NewGraphOnlySnapshotInstaller(apply, graph, spool)
			bounded, ok := delegate.(interface {
				SnapshotTransportLimits() replication.SnapshotTransportLimits
			})
			if !ok {
				t.Fatal("graph-only installer lost its bounded wire codec")
			}
			installer := &snapshotStageGateInstaller{
				SnapshotInstaller: delegate, limits: bounded.SnapshotTransportLimits(), stop: stop,
				headers: make(chan struct{}, 1), results: make(chan snapshotStageGateResult, 1),
			}
			expireOriginal := func() {
				clockMu.Lock()
				defer clockMu.Unlock()
				low, high = low.Add(31*time.Second), high.Add(31*time.Second)
				elapsed += 31 * time.Second
			}
			if tc.expireEOF {
				installer.afterEOF = expireOriginal
			}
			// These hooks preserve the exact checker passed by the native
			// installer. They test the service bridge, not an actual gate wait;
			// the blocking-gate interleaving is covered in service unit tests.
			if tc.expireBegin {
				apply.beforeCheckedBegin = expireOriginal
			}
			if tc.expireFinish {
				apply.beforeCheckedFinish = expireOriginal
			}
			transport, err := provider.NewWorkloadPeerTransport(fixture.runtimes[1], provider.NetConfig{})
			if err != nil {
				t.Fatal(err)
			}
			pump := replication.NewPump(replication.Config{
				NodeID: hlc.NodeID{4}, NamespaceFormat: "namespaced-v1", Peers: []string{fixture.servers[0].URL},
				PeerTransport: transport,
				BackoffMin:    time.Millisecond, BackoffMax: time.Millisecond,
			}, apply, installer)
			done := make(chan error, 1)
			go func() { done <- pump.Run(runCtx) }()
			joined := false
			defer func() {
				stop()
				if !joined {
					select {
					case err := <-done:
						if err != nil {
							t.Error(err)
						}
					case <-ctx.Done():
						t.Error("native staging Pump did not join", ctx.Err())
					}
				}
			}()
			if !expire {
				select {
				case <-peer.held:
				case <-ctx.Done():
					t.Fatal("source did not block its actual native body", ctx.Err())
				}
				select {
				case <-installer.headers:
				case <-ctx.Done():
					t.Fatal("receiver did not consume the native Header", ctx.Err())
				}
				if apply.begins.Load() != 0 || graph.indexBegins.Load() != 0 || fixture.primary[1].SnapshotInstallActive() {
					t.Fatal("blocked body entered live publication")
				}
				stop()
			}
			var observed snapshotStageGateResult
			select {
			case observed = <-installer.results:
			case <-ctx.Done():
				t.Fatal("native staged install did not return", ctx.Err())
			}
			if expire {
				if !observed.completeEOF || observed.header == nil || observed.header.GetCutoffLocalSeq() != 8 ||
					observed.footer == nil || observed.footer.GetVertexCount() != 8 || observed.vertices != 8 || observed.contextErr != nil {
					t.Fatalf("incomplete source or caller cancellation hid original admission check: %+v", observed)
				}
				if observed.err == nil || !strings.Contains(observed.err.Error(), "peer membership is invalid or unavailable") {
					t.Fatalf("expired original native admission = %v", observed.err)
				}
			} else if observed.err == nil || observed.completeEOF || !errors.Is(observed.contextErr, context.Canceled) {
				t.Fatalf("blocked native cancellation = %+v", observed)
			}
			select {
			case err := <-done:
				joined = true
				if err != nil {
					t.Fatal("native staging Pump failed to join", err)
				}
			case <-ctx.Done():
				t.Fatal("native staging Pump did not join", ctx.Err())
			}
			select {
			case err := <-peer.stopped:
				if expire && err != nil {
					t.Fatal("source failed before its complete EOF", err)
				}
			case <-ctx.Done():
				t.Fatal("native source handler did not join", ctx.Err())
			}
			if peer.snapshots.Load() != 1 || peer.dropped.Load() != 0 {
				t.Fatalf("native case retried or lost its initial completion: snapshots=%d dropped=%d", peer.snapshots.Load(), peer.dropped.Load())
			}
			fresh := graphv1connect.NewLanternReplicationServiceClient(fixture.runtimes[1].HTTPClient(), fixture.servers[0].URL)
			status, err := fresh.PeerStatus(ctx, connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: "namespaced-v1"}))
			if err != nil || len(status.Msg.GetOrigins()) != 1 || status.Msg.GetOrigins()[0].GetLastSeq() != 8 {
				t.Fatalf("fresh native admission after rejected Snapshot = %v, %v", status, err)
			}
			var wantBegin, wantReplay int32
			if tc.expireBegin || tc.expireFinish {
				wantBegin = 1
			}
			if tc.expireFinish {
				wantReplay = 1
			}
			if apply.begins.Load() != wantBegin || apply.marks.Load() != wantReplay || apply.mutations.Load() != 0 ||
				graph.indexBegins.Load() != wantReplay || graph.indexFinishes.Load() != wantReplay ||
				apply.finishes.Load() != wantReplay || apply.verifiedFinishes.Load() != 0 {
				t.Fatalf("native guard bridge owners: begin=%d marks=%d mutations=%d index=%d/%d finish=%d verified=%d, want begin=%d replay=%d and no verified finish",
					apply.begins.Load(), apply.marks.Load(), apply.mutations.Load(), graph.indexBegins.Load(), graph.indexFinishes.Load(),
					apply.finishes.Load(), apply.verifiedFinishes.Load(), wantBegin, wantReplay)
			}
			if afterSeq, afterHasSeq := fixture.lastSeq(1); afterSeq != beforeSeq || afterHasSeq != beforeHasSeq {
				t.Fatal("rejected install changed publication log")
			}
			if got := requireOriginResumeCursor(t, fixture.primary[1]); !reflect.DeepEqual(beforeResume, got) {
				t.Fatalf("rejected install changed the acknowledged origin cutoffs: got %+v, want %+v", got, beforeResume)
			}
			if selectedDigest() != beforeDigest {
				t.Fatal("rejected install changed the selected durable state")
			}
			if !tc.expireFinish {
				if !reflect.DeepEqual(beforeGraph, graphs[1].SnapshotReplication()) {
					t.Fatal("pre-publication rejection changed the graph")
				}
			} else {
				// Graph replay completed and submitted the cutoffs while the
				// original admission was valid. Expiry keeps the replay fenced
				// and the last committed origin vector visible for recovery.
				if len(graphs[1].SnapshotReplication().Graph.Vertices) != 9 {
					t.Fatal("finish guard case did not reach complete graph replay")
				}
				for sequence := range 8 {
					key := fmt.Sprintf("data:stage-source-%d", sequence)
					vertex, live := graphs[1].GetVertex(key)
					if !live || vertex.GetString_() != "value" {
						t.Fatalf("finish guard lost staged effect %s", key)
					}
				}
				if resident, live := graphs[1].GetVertex("data:stage-resident"); !live || resident.GetString_() != "value" {
					t.Fatal("finish guard changed the preexisting resident")
				}
			}
			if fixture.primary[1].SnapshotInstallActive() || fixture.primary[1].SnapshotRepairRequired() != (tc.priorFault || tc.expireFinish) {
				t.Fatal("rejected stage changed receiver publication health")
			}
			resident, err := fixture.primary[1].GetVertex(ctx, &pb.GetVertexRequest{Key: "data:stage-resident"})
			if tc.priorFault || tc.expireFinish {
				if connect.CodeOf(err) != connect.CodeFailedPrecondition {
					t.Fatalf("unverified finish or preexisting fault reopened public reads: %v", err)
				}
			} else if err != nil || resident.GetVertex().GetString_() != "value" {
				t.Fatalf("healthy resident became unavailable: %v, %v", resident, err)
			}
			assertGraphSnapshotSpoolReleased(t, spool)
			// A complete source may legitimately retain its original tail for
			// this peer. Do not issue another native Snapshot or disturb that
			// owner. This synthetic terminal input tests receiver disk lease
			// reacquisition only, using the same strategy and directory.
			terminalErr := errors.New("controlled local terminal stream for disk owner reuse")
			terminal := &snapshotStageGateTerminalStream{err: terminalErr}
			vertices := len(graphs[1].SnapshotReplication().Graph.Vertices)
			sourceCursor := requireOriginSequence(t, fixture.primary[1], hlc.NodeID{3})
			result, err := delegate.Install(ctx, terminal)
			// Internal diagnostics wrap this cause without changing its text or
			// Connect status. The same receiver must still reacquire its disk
			// owner and consume exactly one terminal Receive without publishing.
			if !errors.Is(err, terminalErr) || err.Error() != terminalErr.Error() || connect.CodeOf(err) != connect.CodeOf(terminalErr) ||
				terminal.receives != 1 || result.Header != nil || result.Graph != (replication.SnapshotGraphCounts{}) {
				t.Fatalf("same receiver disk owner was not reacquired for one terminal Receive: receives=%d result=%+v err=%v", terminal.receives, result, err)
			}
			if apply.begins.Load() != wantBegin || apply.marks.Load() != wantReplay || apply.mutations.Load() != 0 ||
				graph.indexBegins.Load() != wantReplay || graph.indexFinishes.Load() != wantReplay || apply.finishes.Load() != wantReplay ||
				apply.verifiedFinishes.Load() != 0 || len(graphs[1].SnapshotReplication().Graph.Vertices) != vertices ||
				requireOriginSequence(t, fixture.primary[1], hlc.NodeID{3}) != sourceCursor || requireOriginSequence(t, fixture.primary[1], hlc.NodeID{4}) != 1 ||
				fixture.primary[1].SnapshotInstallActive() || fixture.primary[1].SnapshotRepairRequired() != (tc.priorFault || tc.expireFinish) {
				t.Fatal("synthetic disk-owner check changed native case state")
			}
			if tc.expireFinish {
				finish, retryErr := fixture.primary[1].BeginSnapshotInstallChecked(ctx, func() error { return nil })
				if finish != nil || connect.CodeOf(retryErr) != connect.CodeFailedPrecondition {
					t.Fatalf("retry admitted a native replay with uncommitted effects: %v", retryErr)
				}
			}
			assertGraphSnapshotSpoolReleased(t, spool)
		})
	}
}

// This completion observer receives no work context and cannot renew one.
func snapshotStageGateObservePumpStop(done <-chan error, observerExpiry <-chan time.Time) bool {
	select {
	case <-done:
		return true
	case <-observerExpiry:
		return false
	}
}

func TestSnapshotStageGateObserverAfterCallerDeadline(t *testing.T) {
	// An already-past deadline expires immediately without starting a timer.
	caller, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	callerErr := caller.Err()
	if callerErr != context.DeadlineExceeded {
		t.Fatal("caller deadline control did not expire", callerErr)
	}
	for _, tc := range []struct {
		name   string
		joined bool
	}{
		{name: "completion after caller deadline", joined: true},
		{name: "observer expiry", joined: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, observerExpiry := make(chan error, 1), make(chan time.Time, 1)
			if tc.joined {
				done <- context.Canceled
			} else {
				observerExpiry <- time.Time{}
			}
			if joined := snapshotStageGateObservePumpStop(done, observerExpiry); joined != tc.joined || caller.Err() != callerErr {
				t.Fatalf("observer lost completion or changed the expired caller: joined=%t want=%t caller=%v", joined, tc.joined, caller.Err())
			}
		})
	}
}

func TestSnapshotStageNativeSpoolBeyondMemoryBoundary(t *testing.T) {
	const (
		sourceVertices = 65
		seedBatchSize  = 3
		sourceCommits  = (sourceVertices + seedBatchSize - 1) / seedBatchSize
		relayCapacity  = 4
	)
	qualifiedUTC, began, owner := time.Now().UTC(), time.Now(), new(byte)
	var graphs [2]*graphcache.GraphCache[string, *pb.Vertex]
	var peer *snapshotStageGatePeer
	fixture := newPeerSecurityFixture(t, peerSecurityOptions{
		Now:        func() time.Time { return qualifiedUTC },
		TimeBounds: func() (time.Time, time.Time, error) { return qualifiedUTC, qualifiedUTC, nil },
		Time: func() (provider.PeerTimeObservation, error) {
			return peerWireObservation{owner, qualifiedUTC, qualifiedUTC, time.Since(began)}, nil
		},
		IssuedBefore: time.Minute,
		LogOptions:   func(int) mutationlog.Options { return mutationlog.Options{Capacity: relayCapacity} },
		Mount: func(f *peerSecurityFixture, index int, runtime *service.ServingRuntime, mux *http.ServeMux) {
			graphs[index] = runtime.GraphCache()
			if index != 0 {
				return
			}
			source := runtime.Replication()
			t.Cleanup(source.CloseSnapshotTails)
			peer = &snapshotStageGatePeer{
				LanternReplicationServiceHandler: service.NewLanternReplicationServiceConnectHandler(source),
				source:                           source, stopped: make(chan error, 1),
			}
			_, handler := graphv1connect.NewLanternReplicationServiceHandler(peer)
			for _, method := range []string{"PeerStatus", "Snapshot", "Subscribe"} {
				mux.Handle("/graph.v1.LanternReplicationService/"+method, handler)
			}
		},
	})
	// One incompressible payload per message keeps the real native transfer
	// substantial as well as exceeding the old encoded 64 MiB stage limit.
	payload := make([]byte, 1<<20)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	type seedWriteTiming struct {
		startAfter, duration time.Duration
	}
	var seedTimings [sourceCommits + 1]seedWriteTiming
	attempted := 0
	seedBegan := time.Now()
	seedCtx, seedCancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer seedCancel()
	// A durable write can finish after the seed deadline. Keep earlier calls
	// so the next call reporting expiration does not hide the time spent.
	defer func() {
		t.Logf("large native seed timing: attempted=%d/%d calls(start_after_ns,duration_ns)=%v", attempted, len(seedTimings), seedTimings[:attempted])
	}()
	seedVertices := func(node *service.LanternService, phase string, vertices ...*pb.Vertex) {
		began := time.Now()
		_, err := node.PutVertices(seedCtx, &pb.PutVerticesRequest{Vertices: vertices})
		timing := seedWriteTiming{startAfter: began.Sub(seedBegan), duration: time.Since(began)}
		seedTimings[attempted] = timing
		attempted++
		if err != nil {
			t.Fatalf("large native %s seed write=%d/%d: start_after=%s duration=%s setup_elapsed=%s context_error=%v: %v",
				phase, attempted, len(seedTimings), timing.startAfter, timing.duration, timing.startAfter+timing.duration, seedCtx.Err(), err)
		}
	}
	// Each plural Put advances the source cursor once. The Snapshot still
	// streams one full vertex per frame regardless of the seed batch size.
	for start := 0; start < sourceVertices; start += seedBatchSize {
		var batch []*pb.Vertex
		for index := start; index < min(start+seedBatchSize, sourceVertices); index++ {
			batch = append(batch, &pb.Vertex{
				Key: fmt.Sprintf("data:spool-large-%02d", index), Value: &pb.Vertex_Bytes{Bytes: payload},
			})
		}
		seedVertices(fixture.primary[0], "source", batch...)
	}
	seedVertices(fixture.primary[1], "resident", &pb.Vertex{
		Key: "data:spool-resident", Value: &pb.Vertex_String_{String_: "resident"},
	})
	if first, ok := fixture.firstSeq(0); !ok || first != sourceCommits-relayCapacity+1 {
		t.Fatalf("large source did not require Snapshot: retained first=%d present=%t", first, ok)
	}
	// Source preparation is outside this bounded native transfer. Its
	// admission is minted by the ordinary transport and is never extended.
	callerBegan := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var pumpStart, installEntry, wireEOF, installReturn atomic.Int64
	for _, mark := range []*atomic.Int64{&pumpStart, &installEntry, &wireEOF, &installReturn} {
		mark.Store(-1)
	}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	apply := &snapshotStageGateApply{LanternService: fixture.primary[1]}
	graph := &snapshotStageGateGraph{GraphCache: graphs[1]}
	spool := graphSnapshotSpoolConfig(t)
	delegate := replication.NewGraphOnlySnapshotInstaller(apply, graph, spool)
	bounded := delegate.(interface {
		SnapshotTransportLimits() replication.SnapshotTransportLimits
	})
	installer := &snapshotStageGateInstaller{
		SnapshotInstaller: delegate, limits: bounded.SnapshotTransportLimits(), stop: stop,
		onInstallEntry:  func() { installEntry.Store(int64(time.Since(callerBegan))) },
		afterEOF:        func() { wireEOF.Store(int64(time.Since(callerBegan))) },
		onInstallReturn: func() { installReturn.Store(int64(time.Since(callerBegan))) },
		headers:         make(chan struct{}, 1), results: make(chan snapshotStageGateResult, 1),
	}
	transport, err := provider.NewWorkloadPeerTransport(fixture.runtimes[1], provider.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	pump := replication.NewPump(replication.Config{
		NodeID: hlc.NodeID{4}, NamespaceFormat: "namespaced-v1", Peers: []string{fixture.servers[0].URL},
		PeerTransport: transport, BackoffMin: time.Millisecond, BackoffMax: time.Millisecond,
	}, apply, installer)
	done := make(chan error, 1)
	go func() {
		pumpStart.Store(int64(time.Since(callerBegan)))
		done <- pump.Run(runCtx)
	}()
	joined := false
	defer func() {
		stop()
		if !joined {
			// This observer only waits after stop. It never replaces or
			// extends the original context passed to Pump or Snapshot.
			joined = snapshotStageGateObservePumpStop(done, time.After(time.Second))
			if !joined {
				t.Error("large native spool Pump did not join within the post-stop observer budget")
			}
		}
		t.Logf("large native spool timing: pump_start_ns=%d install_entry_ns=%d wire_eof_ns=%d install_return_ns=%d observed_total_ns=%d caller_error=%v post_stop_joined=%t",
			pumpStart.Load(), installEntry.Load(), wireEOF.Load(), installReturn.Load(), time.Since(callerBegan).Nanoseconds(), ctx.Err(), joined)
	}()
	var observed snapshotStageGateResult
	select {
	case observed = <-installer.results:
	case <-ctx.Done():
		t.Fatal("large native Snapshot did not finish within its original caller budget", ctx.Err())
	}
	if observed.err != nil || observed.contextErr != nil || !observed.completeEOF || observed.header.GetCutoffLocalSeq() != sourceCommits ||
		observed.footer.GetVertexCount() != sourceVertices || observed.vertices != sourceVertices || observed.transportBytes <= 64<<20 {
		t.Fatalf("large native spool result: %+v", observed)
	}
	select {
	case err := <-done:
		joined = true
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("large native spool Pump did not join", ctx.Err())
	}
	select {
	case err := <-peer.stopped:
		if err != nil {
			t.Fatal("large native source did not finish normally", err)
		}
	case <-ctx.Done():
		t.Fatal("large native source did not join", ctx.Err())
	}
	if peer.snapshots.Load() != 1 || peer.dropped.Load() != 0 {
		t.Fatalf("large native case retried or lost its completion: snapshots=%d dropped=%d", peer.snapshots.Load(), peer.dropped.Load())
	}
	if apply.begins.Load() != 1 || apply.marks.Load() != 1 || apply.finishes.Load() != 1 || apply.verifiedFinishes.Load() != 1 ||
		graph.indexBegins.Load() != 1 || graph.indexFinishes.Load() != 1 || fixture.primary[1].SnapshotRepairRequired() || fixture.primary[1].SnapshotInstallActive() {
		t.Fatal("large native Snapshot did not have exactly one verified live install")
	}
	// The verified install and both owners have already finished. Bound this
	// separate readback without borrowing the remaining native transfer time.
	readbackCtx, readbackCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer readbackCancel()
	for index := range sourceVertices {
		key := fmt.Sprintf("data:spool-large-%02d", index)
		response, err := fixture.primary[1].GetVertex(readbackCtx, &pb.GetVertexRequest{Key: key})
		if err != nil {
			t.Fatalf("large native Snapshot readback failed at value %d: %v", index, err)
		}
		if !bytes.Equal(response.GetVertex().GetBytes(), payload) {
			t.Fatalf("large native Snapshot lost exact value %d", index)
		}
	}
	resident, err := fixture.primary[1].GetVertex(readbackCtx, &pb.GetVertexRequest{Key: "data:spool-resident"})
	if err != nil || resident.GetVertex().GetString_() != "resident" || requireOriginSequence(t, fixture.primary[1], hlc.NodeID{3}) != sourceCommits || requireOriginSequence(t, fixture.primary[1], hlc.NodeID{4}) != 1 {
		t.Fatalf("large native Snapshot lost resident or origin cursors: %v, %v", resident, err)
	}
	assertGraphSnapshotSpoolReleased(t, spool)
	t.Logf("native Snapshot accepted %d protobuf payload bytes across %d frames using explicit %d-byte disk quota; verified once, owners joined; no configured-source or load qualification", observed.transportBytes, observed.vertices, spool.MaxDiskBytes)
}

func TestManagedGraphOnlyMixedSnapshotUsesHiddenGeneration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const namespace = "namespaced-v1"
	var configs [2]*provider.Config
	open := func(cfg *provider.Config) (*service.ServingRuntime, error) {
		node, cleanup, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
		if err == nil {
			t.Cleanup(cleanup)
		}
		return node, err
	}
	fixture := newPeerSecurityFixture(t, peerSecurityOptions{
		OpenData: func(i int, path string, id hlc.NodeID, _ mutationlog.Options) (*service.ServingRuntime, error) {
			cfg, err := provider.NewConfig([]string{
				"LANTERN_AUTH_MODE=off", "LANTERN_RECEIPT_MODE=graph-only", fmt.Sprintf("LANTERN_NODE_ID=%x", id[:]),
			})
			if err != nil {
				return nil, err
			}
			cfg.Cache.DataDir, cfg.Search.Enabled, cfg.MutationLog.Capacity = path, false, 1
			configs[i] = cfg
			return open(cfg)
		},
	})
	put := func(node *service.LanternService, key, value string) {
		t.Helper()
		result, err := node.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: value},
		}})
		if err != nil || result.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("put %q: %v/%v", key, result, err)
		}
	}
	putEdge := func(node *service.LanternService, tail, head string, weight float32) {
		t.Helper()
		result, err := node.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: tail, Head: head, Weight: weight}})
		if err != nil || result.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("put Edge %q to %q: %v/%v", tail, head, result, err)
		}
	}
	put(fixture.primary[1], "resident", "receiver-only")
	putEdge(fixture.primary[1], "old-tail", "old-head", 3.5)
	put(fixture.primary[0], "tail", "donor-payload")
	put(fixture.primary[0], "head", "donor-head")
	putEdge(fixture.primary[0], "tail", "head", 7.5)
	if first, ok := fixture.firstSeq(0); !ok || first != 3 {
		t.Fatalf("donor did not retain a gapped suffix: first=%d present=%t", first, ok)
	}
	target := fixture.data[1]
	old, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	prior, err := target.TarpBackupWitness(old.Snapshot, old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	transport, err := provider.NewWorkloadPeerTransport(fixture.runtimes[1], provider.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	pumpCtx, stop := context.WithCancel(ctx)
	defer stop()
	delegate := replication.NewCertifiedGraphOnlySnapshotInstaller(fixture.primary[1], graphSnapshotSpoolConfig(t), target.GraphStore().VolumeBudget())
	bounded := delegate.(interface {
		SnapshotTransportLimits() replication.SnapshotTransportLimits
	})
	installer := &snapshotStageGateInstaller{
		SnapshotInstaller: delegate, limits: bounded.SnapshotTransportLimits(), stop: stop,
		headers: make(chan struct{}, 1), results: make(chan snapshotStageGateResult, 1),
	}
	pump := replication.NewPump(replication.Config{
		NodeID: target.NodeID(), NamespaceFormat: namespace, PeerTransport: transport,
		Peers: []string{fixture.servers[0].URL}, BackoffMin: 10 * time.Millisecond,
	}, fixture.primary[1], installer)
	done := make(chan error, 1)
	go func() { done <- pump.Run(pumpCtx) }()
	result := receiveWithdrawalPhase(t, ctx, installer.results, "managed mixed Snapshot")
	if result.err != nil || !result.completeEOF || result.header.GetGraphOriginSection().GetCount() != 1 ||
		result.header.GetRetiredD4Section() == nil || result.footer.GetEdgeCount() != 1 || result.vertices != 2 {
		t.Fatalf("signed counted mixed Snapshot = %+v", result)
	}
	if err := receiveWithdrawalPhase(t, ctx, done, "Snapshot receiver shutdown"); err != nil {
		t.Fatal(err)
	}
	if got, err := target.TarpBackupWitness(old.Snapshot, old.Generation); err != nil || got != prior {
		t.Fatalf("movement of the selector changed the pinned predecessor: %+v/%v", got, err)
	}

	donorID := fixture.data[0].NodeID()
	check := func(node *service.ServingRuntime) service.TarpBackupWitness {
		t.Helper()
		primary := node.Executor()
		if seq := requireOriginSequence(t, primary, donorID); seq != 3 || primary.SnapshotRepairRequired() {
			t.Fatalf("selected donor Origin=%d, repair=%t", seq, primary.SnapshotRepairRequired())
		}
		for key, want := range map[string]string{"resident": "receiver-only", "tail": "donor-payload"} {
			vertex, err := primary.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
			if err != nil || vertex.GetVertex().GetString_() != want {
				t.Fatalf("selected Vertex %q = %v/%v", key, vertex, err)
			}
		}
		for _, want := range []struct {
			tail, head string
			weight     float32
		}{{"old-tail", "old-head", 3.5}, {"tail", "head", 7.5}} {
			edge, err := primary.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: want.tail, Head: want.head})
			if err != nil || edge.GetEdge().GetWeight() != want.weight {
				t.Fatalf("selected Edge %+v = %v/%v", want, edge, err)
			}
		}
		var selected service.TarpBackupWitness
		if err := node.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if view.Generation <= old.Generation {
				return fmt.Errorf("hidden Snapshot generation %d did not replace %d", view.Generation, old.Generation)
			}
			var err error
			selected, err = node.TarpBackupWitness(view.Snapshot, view.Generation)
			return errors.Join(err, view.Rows().VerifyGraphMetadata(ctx))
		}); err != nil || selected.LocalSeq != prior.LocalSeq+1 {
			t.Fatalf("selected publication witness = %+v/%v", selected, err)
		}
		return selected
	}
	selected := check(target)
	if err := errors.Join(old.Close(), target.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := open(configs[1])
	if err != nil {
		t.Fatal(err)
	}
	if got := check(reopened); got != selected {
		t.Fatalf("restart changed the selected publication witness: %+v, want %+v", got, selected)
	}
}
