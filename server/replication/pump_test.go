package replication

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type receiptIncompatiblePeer struct {
	graphv1connect.UnimplementedLanternReplicationServiceHandler
	subscribes     atomic.Int32
	snapshots      atomic.Int32
	requiredFormat pb.SnapshotFormat
}

func (p *receiptIncompatiblePeer) PeerStatus(context.Context, *connect.Request[pb.PeerStatusRequest]) (*connect.Response[pb.PeerStatusResponse], error) {
	return connect.NewResponse(&pb.PeerStatusResponse{
		RequiredSnapshotFormat: p.requiredFormat,
	}), nil
}

func (p *receiptIncompatiblePeer) Subscribe(_ context.Context, req *connect.Request[pb.SubscribeRequest], _ *connect.ServerStream[pb.SubscribeResponse]) error {
	p.subscribes.Add(1)
	if req.Msg.GetAcceptReceiptEnvelopes() {
		return connect.NewError(connect.CodeInternal, errors.New("legacy Pump unexpectedly opted into receipts"))
	}
	return connect.NewError(connect.CodeInvalidArgument, errors.New("receipt envelope requires opt-in"))
}

func (p *receiptIncompatiblePeer) Snapshot(context.Context, *connect.Request[pb.SnapshotRequest], *connect.ServerStream[pb.SnapshotResponse]) error {
	p.snapshots.Add(1)
	return connect.NewError(connect.CodeInternal, errors.New("receipt mismatch must not trigger graph-only Snapshot"))
}

func TestPumpReceiptIncompatibilityDoesNotSnapshot(t *testing.T) {
	peer := &receiptIncompatiblePeer{requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(peer))
	srv := httptest.NewUnstartedServer(mux)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pump := NewPump(Config{HTTPClient: defaultH2CClient()}, nil, NewGraphOnlySnapshotInstaller(nil, nil))
	if err := pump.session(ctx, srv.URL); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("incompatible receipt stream = %v, want InvalidArgument", err)
	}
	if got := peer.subscribes.Load(); got != 1 {
		t.Fatalf("Subscribe calls = %d, want 1", got)
	}
	if got := peer.snapshots.Load(); got != 0 {
		t.Fatalf("graph-only Snapshot calls = %d, want 0", got)
	}
}

func TestPumpRejectsIncompatibleSnapshotRequirementBeforeSubscribe(t *testing.T) {
	for _, format := range []pb.SnapshotFormat{
		pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED,
		pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		pb.SnapshotFormat(99),
	} {
		t.Run(format.String(), func(t *testing.T) {
			peer := &receiptIncompatiblePeer{requiredFormat: format}
			mux := http.NewServeMux()
			mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(peer))
			srv := httptest.NewUnstartedServer(mux)
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv.Config.Protocols = protocols
			srv.Start()
			t.Cleanup(srv.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			pump := NewPump(Config{HTTPClient: defaultH2CClient()}, nil, NewGraphOnlySnapshotInstaller(nil, nil))
			if err := pump.session(ctx, srv.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("Snapshot requirement %v: %v, want FailedPrecondition", format, err)
			}
			if got := peer.subscribes.Load(); got != 0 {
				t.Fatalf("Subscribe calls = %d, want 0", got)
			}
			if got := peer.snapshots.Load(); got != 0 {
				t.Fatalf("Snapshot calls = %d, want 0", got)
			}
		})
	}
}

type bootstrapCount struct {
	nopLifecycle
	count int
}

func (b *bootstrapCount) MarkBootstrapped() { b.count++ }

type idleBootstrapPeer struct {
	*installerTestPeer
	subscribed chan struct{}
}

func (p idleBootstrapPeer) Subscribe(ctx context.Context, _ *connect.Request[pb.SubscribeRequest], stream *connect.ServerStream[pb.SubscribeResponse]) error {
	stream.ResponseHeader().Set(rpcwire.ReplicationStreamAdmissionHeader, rpcwire.ReplicationStreamAccepted)
	if err := stream.Send(nil); err != nil {
		return err
	}
	close(p.subscribed)
	<-ctx.Done()
	return ctx.Err()
}

type bootstrapSignal struct {
	nopLifecycle
	ready chan struct{}
}

func (b bootstrapSignal) MarkBootstrapped() { close(b.ready) }

func TestPumpBootstrapsAnIdleSubscription(t *testing.T) {
	for _, tc := range []struct {
		name    string
		managed bool
	}{{"embedded", false}, {"signed", true}} {
		t.Run(tc.name, func(t *testing.T) {
			format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
			own := hlc.NodeID{0x74}
			peer := idleBootstrapPeer{
				installerTestPeer: &installerTestPeer{requiredFormat: format, selfOrigin: hlc.NodeID{0x75}},
				subscribed:        make(chan struct{}),
			}
			bootstrap := bootstrapSignal{ready: make(chan struct{})}
			config := Config{NodeID: own, HTTPClient: defaultH2CClient(), Lifecycle: bootstrap}
			var srv *httptest.Server
			if tc.managed {
				peer.namespaceFormat, config.NamespaceFormat = keyspace.Version, keyspace.Version
				srv, config.PeerTransport = startTailMetadataPeer(t, peer)
			} else {
				srv = startInstallerTestPeer(t, peer)
			}
			state := &cursorTestState{cursor: map[string]uint64{hex.EncodeToString(own[:]): 1}}
			pump := NewPump(config, state, &scriptedSnapshotInstaller{required: format})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			done := make(chan error, 1)
			go func() { done <- pump.session(ctx, srv.URL) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			for _, signal := range []<-chan struct{}{peer.subscribed, bootstrap.ready} {
				select {
				case <-signal:
				case <-ctx.Done():
					t.Fatal("idle subscription needs no mutation to prove bootstrap")
				}
			}
		})
	}
}

func TestPumpUsesInjectedSnapshotInstaller(t *testing.T) {
	header := &pb.SnapshotHeader{
		Format:             pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		CutoffSeqPerOrigin: map[string]uint64{"origin-a": 7},
		CutoffLocalSeq:     20,
	}
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		header:            header,
		gapFirstSubscribe: true,
	}
	server := startInstallerTestPeer(t, peer)
	installer := &scriptedSnapshotInstaller{
		required: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
	}
	bootstrap := &bootstrapCount{}
	config := Config{
		Lifecycle:  bootstrap,
		HTTPClient: defaultH2CClient(),
	}
	pump := NewPump(config, nil, installer)
	config.SearchConfigFingerprint = "later-desired-search"
	var absent *Pump
	if absent.SearchConfigFingerprint() != "" || pump.SearchConfigFingerprint() != "" {
		t.Fatal("worker fingerprint did not retain its actual constructor value")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := pump.session(ctx, server.URL); err != nil {
		t.Fatalf("session with injected installer: %v", err)
	}
	if bootstrap.count != 2 {
		t.Fatalf("bootstrap observations = %d, want handshake and completed Snapshot install", bootstrap.count)
	}
	if got := installer.installCount(); got != 1 {
		t.Fatalf("installer calls = %d, want 1", got)
	}
	subscribes, snapshots := peer.requests()
	if len(snapshots) != 1 ||
		snapshots[0].GetRequiredFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		t.Fatalf("Snapshot requests = %+v, want one RECEIPT request", snapshots)
	}
	if len(subscribes) != 2 {
		t.Fatalf("Subscribe requests = %d, want 2", len(subscribes))
	}
	for index, request := range subscribes {
		if !request.GetAcceptReceiptEnvelopes() {
			t.Fatalf("Subscribe[%d] did not opt in to receipt envelopes", index)
		}
	}
	if got := subscribes[1].GetFromSeqPerOrigin()["origin-a"]; got != 8 {
		t.Fatalf("resumed origin cursor = %d, want 8", got)
	}
	if got := subscribes[1].GetFromLocalSeq(); got != 21 {
		t.Fatalf("resumed local cursor = %d, want 21", got)
	}
}

func TestPumpSnapshotResumeUsesCommittedOriginVector(t *testing.T) {
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		gapFirstSubscribe: true,
		header: &pb.SnapshotHeader{
			Format:             pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
			CutoffSeqPerOrigin: map[string]uint64{"origin-a": 7, "origin-b": 12},
			CutoffLocalSeq:     20,
		},
		resumeFloor: map[string]uint64{"origin-a": 30, "origin-b": 13, "origin-c": 2},
	}
	server := startInstallerTestPeer(t, peer)
	state := &cursorTestState{cursor: map[string]uint64{
		"origin-a": 30,
		"origin-b": 9,
		"origin-c": 2,
	}}
	installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	pump := NewPump(Config{
		HTTPClient: defaultH2CClient(),
	}, state, installer)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := pump.session(ctx, server.URL); err != nil {
		t.Fatalf("session after Snapshot with advanced local origin: %v", err)
	}
	subscribes, snapshots := peer.requests()
	if len(snapshots) != 1 || len(subscribes) != 2 {
		t.Fatalf("requests: %d Snapshots, %d Subscribes; want one Snapshot and one retry", len(snapshots), len(subscribes))
	}
	want := map[string]uint64{"origin-a": 30, "origin-b": 13, "origin-c": 2}
	if got := subscribes[1].GetFromSeqPerOrigin(); !maps.Equal(got, want) {
		t.Fatalf("post-Snapshot origin cursor = %v, want %v", got, want)
	}
	if got := subscribes[1].GetFromLocalSeq(); got != 21 {
		t.Fatalf("post-Snapshot local cursor = %d, want 21", got)
	}
}

func TestPumpReconnectUsesCommittedOriginVector(t *testing.T) {
	peer := &installerTestPeer{requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	server := startInstallerTestPeer(t, peer)
	state := &cursorTestState{cursor: map[string]uint64{"origin-a": 5, "origin-b": 9}}
	pump := NewPump(Config{HTTPClient: defaultH2CClient()}, state, NewGraphOnlySnapshotInstaller(state, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := pump.session(ctx, server.URL); err != nil {
		t.Fatalf("reconnect with committed vector: %v", err)
	}
	subscribes, snapshots := peer.requests()
	if len(subscribes) != 1 || len(snapshots) != 0 ||
		!maps.Equal(subscribes[0].GetFromSeqPerOrigin(), state.cursor) ||
		subscribes[0].GetFromLocalSeq() != 0 {
		t.Fatalf("ordinary reconnect = (%+v, %+v), want complete vector without Snapshot", subscribes, snapshots)
	}

	state.err = errors.New("committed cursor unavailable")
	if err := pump.session(ctx, server.URL); !errors.Is(err, state.err) {
		t.Fatalf("cursor capture error = %v, want %v", err, state.err)
	}
	subscribes, snapshots = peer.requests()
	if len(subscribes) != 1 || len(snapshots) != 0 {
		t.Fatalf("cursor capture failure opened a stream or Snapshot: (%d, %d)", len(subscribes), len(snapshots))
	}
}

func TestPumpReconnectsAfterCleanSubscribeEOF(t *testing.T) {
	peer := &installerTestPeer{requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	server := startInstallerTestPeer(t, peer)
	origin := hlc.NodeID{1}
	cursor := map[string]uint64{hex.EncodeToString(origin[:]): 7}
	state := &cursorTestState{cursor: cursor}
	pump := NewPump(Config{
		Peers: []string{server.URL}, HTTPClient: defaultH2CClient(),
		BackoffMin: 10 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
	}, state, NewGraphOnlySnapshotInstaller(state, nil))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- pump.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitFor(t, "reconnect after clean wire EOF", func() bool {
		requests, _ := peer.requests()
		return len(requests) >= 2
	})
	requests, snapshots := peer.requests()
	if len(snapshots) != 0 {
		t.Fatalf("clean EOF requested %d Snapshots", len(snapshots))
	}
	for _, request := range requests {
		if !maps.Equal(request.GetFromSeqPerOrigin(), cursor) || request.GetFromLocalSeq() != 0 {
			t.Fatalf("reconnect changed the committed cursor: %v", request)
		}
	}
}

func TestPumpCancelsOriginCursorBeforeSubscribe(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cancelCall int
	}{
		{name: "initial", cancelCall: 1},
		{name: "after Snapshot", cancelCall: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			afterSnapshot := tc.cancelCall == 2
			format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
			peer := &installerTestPeer{
				requiredFormat: format, gapFirstSubscribe: afterSnapshot,
				header: &pb.SnapshotHeader{
					Format: format, CutoffSeqPerOrigin: map[string]uint64{"origin-a": 7}, CutoffLocalSeq: 20,
				},
			}
			server := startInstallerTestPeer(t, peer)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			state := &contextualCursorTestState{
				cursorTestState: cursorTestState{err: errors.New("native Pump used context-free capture")},
				capture: func(got context.Context) (map[string]uint64, error) {
					if got != ctx {
						t.Fatal("Pump changed the context admitted for the cursor")
					}
					calls++
					if calls == tc.cancelCall {
						cancel()
					}
					// A returned vector must be discarded even if the provider
					// finishes its last read concurrently with cancellation.
					return map[string]uint64{"origin-a": 3}, nil
				},
			}
			pump := NewPump(Config{HTTPClient: defaultH2CClient()}, state, &scriptedSnapshotInstaller{required: format})
			if err := pump.session(ctx, server.URL); !errors.Is(err, context.Canceled) || calls != tc.cancelCall {
				t.Fatalf("Pump session = %v with %d cursor captures", err, calls)
			}
			subscribes, snapshots := peer.requests()
			if len(subscribes) != tc.cancelCall-1 || len(snapshots) != tc.cancelCall-1 {
				t.Fatalf("canceled capture emitted Subscribe or Snapshot: %d/%d", len(subscribes), len(snapshots))
			}
		})
	}
}

type selfEchoCursorState struct {
	*cursorTestState
	safe bool
}

func (s *selfEchoCursorState) CanSkipSelfEcho(hlc.NodeID) bool { return s.safe }

func TestPumpFiltersProvenGraphOnlySelfEchoAtSource(t *testing.T) {
	own := hlc.NodeID{0x71}
	remote := hlc.NodeID{0x72}
	key := hex.EncodeToString(own[:])
	for _, tc := range []struct {
		name       string
		safe       bool
		receipt    bool
		localNext  uint64
		remoteLast uint64
		want       uint64
	}{
		{"healthy_graph_only", true, false, 6, 5, math.MaxUint64},
		{"local_publication_fault", false, false, 6, 5, 6},
		{"receipt_WAL", true, true, 6, 5, 6},
		{"peer_origin_ahead", true, false, 6, 6, 0},
		{"cold_origin_not_yet_seen", true, false, 1, 0, 1},
		{"cold_origin_missing_cursor", true, false, 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
			if tc.receipt {
				format = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
			}
			peer := &installerTestPeer{
				requiredFormat: format,
				selfOrigin:     remote,
				extraOrigins: []*pb.OriginState{{
					Origin: own[:], LastSeq: tc.remoteLast,
				}},
			}
			srv := startInstallerTestPeer(t, peer)
			committed := make(map[string]uint64)
			if tc.localNext != 0 {
				committed[key] = tc.localNext
			}
			state := &selfEchoCursorState{
				cursorTestState: &cursorTestState{cursor: committed},
				safe:            tc.safe,
			}
			installer := &scriptedSnapshotInstaller{required: format}
			bootstrap := &bootstrapCount{}
			pump := NewPump(Config{
				NodeID: own, HTTPClient: defaultH2CClient(), Lifecycle: bootstrap,
			}, state, installer)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			err := pump.session(ctx, srv.URL)
			if status := peer.statusRequests(); len(status) != 1 || !bytes.Equal(status[0].GetOrigin(), own[:]) {
				t.Fatalf("ordinary Pump must request its local Origin point: %v", status)
			}
			subscribes, snapshots := peer.requests()
			if tc.want == 0 {
				if connect.CodeOf(err) != connect.CodeFailedPrecondition ||
					len(subscribes) != 0 || len(snapshots) != 1 || installer.installCount() != 1 || bootstrap.count != 0 {
					t.Fatalf("missing own history = %v, subscribes=%d snapshots=%d installs=%d bootstrap=%d; want verified repair before Subscribe and readiness",
						err, len(subscribes), len(snapshots), installer.installCount(), bootstrap.count)
				}
			} else if err != nil || len(subscribes) != 1 || len(snapshots) != 0 ||
				bootstrap.count != 1 || subscribes[0].GetFromSeqPerOrigin()[key] != tc.want {
				t.Fatalf("self-origin Subscribe = %v, requests=%v, snapshots=%d bootstrap=%d; want origin cursor %d",
					err, subscribes, len(snapshots), bootstrap.count, tc.want)
			}
			if state.cursor[key] != tc.localNext {
				t.Fatalf("committed local cursor was mutated: %v", state.cursor)
			}
		})
	}
}

type coldSelfEchoState struct {
	origin      hlc.NodeID
	allowFilter bool
	seq         atomic.Uint64
	applied     atomic.Int32
}

func (s *coldSelfEchoState) SubscribeResumeCursorContext(context.Context) (map[string]uint64, error) {
	return map[string]uint64{hex.EncodeToString(s.origin[:]): s.seq.Load() + 1}, nil
}

func (s *coldSelfEchoState) LocalSeq(origin hlc.NodeID) uint64 {
	if origin == s.origin {
		return s.seq.Load()
	}
	return 0
}

func (s *coldSelfEchoState) CanSkipSelfEcho(origin hlc.NodeID) bool {
	return s.allowFilter && origin == s.origin && s.seq.Load() != 0
}

func (s *coldSelfEchoState) ApplyMutation(context.Context, *pb.Mutation) error {
	s.applied.Add(1)
	return nil
}

type coldSelfEchoPeer struct {
	graphv1connect.UnimplementedLanternReplicationServiceHandler
	state    *coldSelfEchoState
	remote   hlc.NodeID
	format   pb.SnapshotFormat
	mu       sync.Mutex
	requests []*pb.SubscribeRequest
	snapshot atomic.Int32
}

func (p *coldSelfEchoPeer) PeerStatus(context.Context, *connect.Request[pb.PeerStatusRequest]) (*connect.Response[pb.PeerStatusResponse], error) {
	response := &pb.PeerStatusResponse{
		SelfOrigin:             p.remote[:],
		RequiredSnapshotFormat: p.format,
	}
	if seq := p.state.seq.Load(); seq != 0 {
		response.Origins = []*pb.OriginState{{Origin: p.state.origin[:], LastSeq: seq}}
	}
	return connect.NewResponse(response), nil
}

func (p *coldSelfEchoPeer) Subscribe(
	_ context.Context, req *connect.Request[pb.SubscribeRequest], stream *connect.ServerStream[pb.SubscribeResponse],
) error {
	p.mu.Lock()
	p.requests = append(p.requests, proto.Clone(req.Msg).(*pb.SubscribeRequest))
	attempt := len(p.requests)
	p.mu.Unlock()
	if attempt == 1 {
		p.state.seq.Store(1)
		return stream.Send(&pb.SubscribeResponse{Event: &pb.SubscribeResponse_Mutation{
			Mutation: &pb.Mutation{Origin: p.state.origin[:], Seq: 1},
		}})
	}
	return stream.Send(&pb.SubscribeResponse{Event: &pb.SubscribeResponse_Mutation{
		Mutation: &pb.Mutation{Origin: p.remote[:], Seq: 1},
	}})
}

func (p *coldSelfEchoPeer) Snapshot(context.Context, *connect.Request[pb.SnapshotRequest], *connect.ServerStream[pb.SnapshotResponse]) error {
	p.snapshot.Add(1)
	return connect.NewError(connect.CodeInternal, errors.New("cold self-echo must not trigger Snapshot"))
}

type coldSelfEchoMetrics struct {
	nopMetrics
	mu          sync.Mutex
	disconnects []string
	dropped     atomic.Int32
	clean       chan struct{}
}

func (m *coldSelfEchoMetrics) OnPumpDisconnect(_ string, reason string) {
	m.mu.Lock()
	m.disconnects = append(m.disconnects, reason)
	m.mu.Unlock()
	if reason == "clean" {
		select {
		case m.clean <- struct{}{}:
		default:
		}
	}
}

func (m *coldSelfEchoMetrics) OnPumpDropSelfEcho(string) { m.dropped.Add(1) }

func TestPumpColdSelfEchoUpgradesSourceFilterOnlyWhenSafe(t *testing.T) {
	own := hlc.NodeID{0x71}
	remote := hlc.NodeID{0x72}
	key := hex.EncodeToString(own[:])
	for _, tc := range []struct {
		name        string
		allowFilter bool
		format      pb.SnapshotFormat
		wantCursor  uint64
		wantReasons []string
		wantApplied int32
	}{
		{"graph only", true, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, math.MaxUint64, []string{"self_echo_upgrade", "clean"}, 1},
		{"unproven prefix", false, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, 0, []string{"clean"}, 0},
		{"receipt continuity", true, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, 0, []string{"clean"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &coldSelfEchoState{origin: own, allowFilter: tc.allowFilter}
			peer := &coldSelfEchoPeer{state: state, remote: remote, format: tc.format}
			srv := startInstallerTestPeer(t, peer)
			metrics := &coldSelfEchoMetrics{clean: make(chan struct{}, 1)}
			cfg := Config{
				NodeID: own, HTTPClient: defaultH2CClient(), Metrics: metrics,
				BackoffMin: 5 * time.Second,
			}
			installer := NewGraphOnlySnapshotInstaller(state, nil)
			if tc.format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
				installer = &scriptedSnapshotInstaller{required: tc.format}
			}
			pump := NewPump(cfg, state, installer)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				pump.runPeer(ctx, srv.URL)
				close(done)
			}()
			select {
			case <-metrics.clean:
			case <-ctx.Done():
				t.Fatal("Pump did not finish the stream after checking the source filter")
			}
			cancel()
			<-done
			peer.mu.Lock()
			requests := append([]*pb.SubscribeRequest(nil), peer.requests...)
			peer.mu.Unlock()
			if len(requests) != len(tc.wantReasons) || len(requests) == 0 {
				t.Fatalf("Subscribe attempts = %d, want %d", len(requests), len(tc.wantReasons))
			}
			if requests[0].GetFromSeqPerOrigin()[key] != 1 {
				t.Fatalf("initial cursor = %v, want 1", requests[0].GetFromSeqPerOrigin())
			}
			if tc.wantCursor != 0 && requests[1].GetFromSeqPerOrigin()[key] != tc.wantCursor {
				t.Fatalf("reopened cursor = %v, want source-side filter", requests[1].GetFromSeqPerOrigin())
			}
			if tc.format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT && !requests[0].GetAcceptReceiptEnvelopes() {
				t.Fatal("receipt stream did not opt in to receipt envelopes")
			}
			metrics.mu.Lock()
			reasons := append([]string(nil), metrics.disconnects...)
			metrics.mu.Unlock()
			if !slices.Equal(reasons, tc.wantReasons) || metrics.dropped.Load() != 1 ||
				state.applied.Load() != tc.wantApplied || peer.snapshot.Load() != 0 {
				t.Fatalf("disconnect=%v selfEcho=%d applied=%d snapshots=%d, want %v/1/%d/0",
					reasons, metrics.dropped.Load(), state.applied.Load(), peer.snapshot.Load(),
					tc.wantReasons, tc.wantApplied)
			}
		})
	}
}

func TestPumpRepairsOwnFrameAfterStalePeerStatus(t *testing.T) {
	own := hlc.NodeID{0x74}
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		selfOrigin:        hlc.NodeID{0x75},
		subscribeMutation: &pb.Mutation{Origin: own[:], Seq: 3},
	}
	srv := startInstallerTestPeer(t, peer)
	state := &cursorTestState{
		fixedLocalState: fixedLocalState{seq: 1},
		cursor:          map[string]uint64{hex.EncodeToString(own[:]): 2},
	}
	installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	pump := NewPump(Config{
		NodeID: own, HTTPClient: defaultH2CClient(),
	}, state, installer)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := pump.session(ctx, srv.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("uncommitted local-origin frame = %v, want failed repair", err)
	}
	subscribes, snapshots := peer.requests()
	if len(subscribes) != 2 || len(snapshots) != 1 || installer.installCount() != 1 {
		t.Fatalf("stale status must trigger Snapshot before retry: subscribes=%d snapshots=%d installs=%d",
			len(subscribes), len(snapshots), installer.installCount())
	}
}

func TestPumpRejectsDuplicatePeerNodeID(t *testing.T) {
	own := hlc.NodeID{0x73}
	peer := &installerTestPeer{
		requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		selfOrigin:     own,
	}
	srv := startInstallerTestPeer(t, peer)
	state := &cursorTestState{cursor: map[string]uint64{hex.EncodeToString(own[:]): 1}}
	pump := NewPump(Config{NodeID: own, HTTPClient: defaultH2CClient()}, state, NewGraphOnlySnapshotInstaller(state, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := pump.session(ctx, srv.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("duplicate NodeID = %v, want FailedPrecondition", err)
	}
	subscribes, snapshots := peer.requests()
	if len(subscribes) != 0 || len(snapshots) != 0 {
		t.Fatalf("duplicate NodeID opened Subscribe/Snapshot: %d/%d", len(subscribes), len(snapshots))
	}
}

type disconnectRecordingMetrics struct {
	nopMetrics
	reasons []string
}

func (m *disconnectRecordingMetrics) OnPumpDisconnect(_ string, reason string) {
	m.reasons = append(m.reasons, reason)
}

func TestPumpTransientPeerGapReconnectsWithoutSnapshot(t *testing.T) {
	origin := hlc.NodeID{0x45}
	key := hex.EncodeToString(origin[:])
	for _, test := range []struct {
		name string
		err  error
	}{
		{"subscriber stream closed", replicationstatus.TransientGap(replicationstatus.ReasonSubscriberStreamClosed, errors.New("gapped"))},
		{"remote publication fault", replicationstatus.TransientGap(replicationstatus.ReasonPublicationFault, errors.New("gapped"))},
		{"untyped precondition", connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped"))},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer := &installerTestPeer{
				requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
				firstSubscribeErr: test.err,
				subscribeMutation: &pb.Mutation{Origin: origin[:], Seq: 6},
			}
			server := startInstallerTestPeer(t, peer)
			state := &cursorTestState{cursor: map[string]uint64{key: 6}}
			metrics := &disconnectRecordingMetrics{}
			pump := NewPump(Config{HTTPClient: defaultH2CClient(), Metrics: metrics}, state, NewGraphOnlySnapshotInstaller(state, nil))
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			if err := pump.session(ctx, server.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("transient peer gap = %v, want FailedPrecondition", err)
			}
			subscribes, snapshots := peer.requests()
			if len(subscribes) != 1 || len(snapshots) != 0 || subscribes[0].GetFromSeqPerOrigin()[key] != 6 {
				t.Fatalf("first Subscribe = %+v, Snapshots = %+v", subscribes, snapshots)
			}
			state.cursor = map[string]uint64{key: 7}
			if err := pump.session(ctx, server.URL); err != nil {
				t.Fatalf("reconnect from committed cursor: %v", err)
			}
			subscribes, snapshots = peer.requests()
			if len(subscribes) != 2 || len(snapshots) != 0 ||
				subscribes[1].GetFromSeqPerOrigin()[key] != 7 || subscribes[1].GetFromLocalSeq() != 0 {
				t.Fatalf("reconnect = %+v, Snapshots = %+v, want origin 7 without Snapshot", subscribes, snapshots)
			}
			if !slices.Equal(metrics.reasons, []string{"subscribe_failed", "clean"}) {
				t.Fatalf("disconnect metrics = %v, want failure followed by clean", metrics.reasons)
			}
		})
	}
}

type publicationFaultOnceApplier struct{ calls int }

func (a *publicationFaultOnceApplier) ApplyMutation(context.Context, *pb.Mutation) error {
	a.calls++
	if a.calls == 1 {
		return replicationstatus.TransientGap(replicationstatus.ReasonPublicationFault, errors.New("local publication failed"))
	}
	return nil
}

func TestPumpLocalPublicationFaultStillInstallsSnapshot(t *testing.T) {
	origin := hlc.NodeID{0x46}
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		subscribeMutation: &pb.Mutation{Origin: origin[:], Seq: 1},
	}
	server := startInstallerTestPeer(t, peer)
	installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	apply := &publicationFaultOnceApplier{}
	pump := NewPump(Config{HTTPClient: defaultH2CClient()}, apply, installer)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := pump.session(ctx, server.URL); err != nil {
		t.Fatalf("local publication repair: %v", err)
	}
	subscribes, snapshots := peer.requests()
	if len(subscribes) != 2 || len(snapshots) != 1 || installer.installCount() != 1 || apply.calls != 2 {
		t.Fatalf("local fault recovery: subscribes=%d snapshots=%d installs=%d applies=%d",
			len(subscribes), len(snapshots), installer.installCount(), apply.calls)
	}
}

type activeSnapshotApplier struct {
	active bool
	calls  int
}

func (a *activeSnapshotApplier) ApplyMutation(context.Context, *pb.Mutation) error {
	a.calls++
	if a.active {
		return replicationstatus.TransientGap(
			replicationstatus.ReasonPublicationFault, errors.New("local Snapshot is installing"))
	}
	return nil
}

func (a *activeSnapshotApplier) SnapshotInstallActive() bool { return a.active }

func TestPumpDefersLocalSnapshotRepairUntilInstallerFinishes(t *testing.T) {
	origin := hlc.NodeID{0x48}
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		subscribeMutation: &pb.Mutation{Origin: origin[:], Seq: 1},
	}
	server := startInstallerTestPeer(t, peer)
	installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	apply := &activeSnapshotApplier{active: true}
	pump := NewPump(Config{HTTPClient: defaultH2CClient()}, apply, installer)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := pump.session(ctx, server.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("active local install = %v, want deferred FailedPrecondition", err)
	}
	subscribes, snapshots := peer.requests()
	if len(subscribes) != 1 || len(snapshots) != 0 || installer.installCount() != 0 {
		t.Fatalf("active install started competing Snapshot: subscribes=%d snapshots=%d installs=%d",
			len(subscribes), len(snapshots), installer.installCount())
	}
	apply.active = false
	if err := pump.session(ctx, server.URL); err != nil {
		t.Fatalf("retry after verified install: %v", err)
	}
	subscribes, snapshots = peer.requests()
	if len(subscribes) != 2 || len(snapshots) != 0 || apply.calls != 2 {
		t.Fatalf("retry after verified install: subscribes=%d snapshots=%d applies=%d",
			len(subscribes), len(snapshots), apply.calls)
	}
}

type retryProgressPeer struct {
	graphv1connect.UnimplementedLanternReplicationServiceHandler
	attempts atomic.Int32
}

func (*retryProgressPeer) PeerStatus(context.Context, *connect.Request[pb.PeerStatusRequest]) (*connect.Response[pb.PeerStatusResponse], error) {
	return connect.NewResponse(&pb.PeerStatusResponse{
		RequiredSnapshotFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}), nil
}

func (p *retryProgressPeer) Subscribe(
	_ context.Context, _ *connect.Request[pb.SubscribeRequest], stream *connect.ServerStream[pb.SubscribeResponse],
) error {
	if p.attempts.Add(1) == 3 {
		if err := stream.Send(&pb.SubscribeResponse{Event: &pb.SubscribeResponse_Mutation{
			Mutation: &pb.Mutation{Origin: []byte{0x58}, Seq: 1},
		}}); err != nil {
			return err
		}
	}
	return replicationstatus.TransientGap(
		replicationstatus.ReasonSubscriberStreamClosed, errors.New("subscriber closed"))
}

type acceptingMutationApplier struct{}

func (acceptingMutationApplier) ApplyMutation(context.Context, *pb.Mutation) error { return nil }

type retryDisconnectMetrics struct {
	nopMetrics
	disconnected chan struct{}
}

func (m *retryDisconnectMetrics) OnPumpDisconnect(string, string) {
	m.disconnected <- struct{}{}
}

func TestPumpReconnectBackoffResetsAfterAppliedFrame(t *testing.T) {
	peer := &retryProgressPeer{}
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(peer))
	srv := httptest.NewUnstartedServer(mux)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	defer srv.Close()

	var logs bytes.Buffer
	metrics := &retryDisconnectMetrics{disconnected: make(chan struct{}, 8)}
	pump := NewPump(Config{
		HTTPClient: defaultH2CClient(), BackoffMin: 5 * time.Millisecond,
		BackoffMax: 80 * time.Millisecond, Metrics: metrics,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	}, acceptingMutationApplier{}, NewGraphOnlySnapshotInstaller(acceptingMutationApplier{}, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		pump.runPeer(ctx, srv.URL)
		close(done)
	}()
	for range 5 {
		select {
		case <-metrics.disconnected:
		case <-ctx.Done():
			t.Fatal("pump did not complete five reconnect attempts")
		}
	}
	cancel()
	<-done
	var retries []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "replication pump: peer session error") {
			retries = append(retries, line)
		}
	}
	if len(retries) < 4 {
		t.Fatalf("reconnect logs = %v, want four attempts", retries)
	}
	for i, want := range []string{"backoff=5ms", "backoff=10ms", "backoff=5ms", "backoff=10ms"} {
		if !strings.Contains(retries[i], want) {
			t.Fatalf("reconnect attempt %d: %s, want %s", i+1, retries[i], want)
		}
	}
}

func TestReplicationWorkersRequireSelectedSnapshotInstaller(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installer SnapshotInstaller
	}{
		{name: "missing"},
		{name: "unsupported", installer: &scriptedSnapshotInstaller{
			required: pb.SnapshotFormat(99), compatible: func(pb.SnapshotFormat) bool { return true },
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := &installerTestPeer{requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
				selfOrigin: hlc.NodeID{2}, originSeq: 1, gapFirstSubscribe: true}
			server := startInstallerTestPeer(t, peer)
			pump := NewPump(Config{}, nil, tc.installer)
			anti := NewAntiEntropy(AntiEntropyConfig{Pump: pump}, fixedLocalState{}, nil, tc.installer)
			if pump.installer != tc.installer || anti.installer != tc.installer {
				t.Fatal("worker substituted a different installer")
			}
			if err := pump.session(t.Context(), server.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("Pump session = %v", err)
			}
			anti.tickPeer(t.Context(), server.URL)
			if _, err := pump.snapshot(t.Context(), server.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("Pump Snapshot = %v", err)
			}
			if err := anti.snapshotFrom(t.Context(), server.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("AntiEntropy Snapshot = %v", err)
			}
			if subs, snaps := peer.requests(); len(subs) != 0 || len(snaps) != 0 || anti.snapshotResumeLocal(server.URL) != 0 {
				t.Fatalf("unselected recovery advanced: Subscribe=%d Snapshot=%d resume=%d", len(subs), len(snaps), anti.snapshotResumeLocal(server.URL))
			}
		})
	}
}

func TestPumpInjectedSnapshotInstallerRejectsIncompatibleFormats(t *testing.T) {
	for _, tc := range []struct {
		name           string
		statusFormat   pb.SnapshotFormat
		headerFormat   pb.SnapshotFormat
		wantSubscribes int
		wantSnapshots  int
	}{
		{
			name:         "legacy PeerStatus is not receipt compatible",
			statusFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED,
		},
		{
			name:         "graph PeerStatus is not receipt compatible",
			statusFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		},
		{
			name:         "removed numeric PeerStatus is not receipt compatible",
			statusFormat: pb.SnapshotFormat(2),
		},
		{
			name:           "legacy header is rejected before installer",
			statusFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			headerFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED,
			wantSubscribes: 1,
			wantSnapshots:  1,
		},
		{
			name:           "graph header is rejected before installer",
			statusFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			headerFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
			wantSubscribes: 1,
			wantSnapshots:  1,
		},
		{
			name:           "removed numeric header is rejected before installer",
			statusFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			headerFormat:   pb.SnapshotFormat(2),
			wantSubscribes: 1,
			wantSnapshots:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installer := &scriptedSnapshotInstaller{
				required: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
				// Even a permissive implementation cannot weaken the driver's
				// exact RECEIPT downgrade boundary.
				compatible: func(pb.SnapshotFormat) bool { return true },
			}
			peer := &installerTestPeer{
				requiredFormat:    tc.statusFormat,
				header:            &pb.SnapshotHeader{Format: tc.headerFormat},
				gapFirstSubscribe: true,
			}
			server := startInstallerTestPeer(t, peer)
			bootstrap := &bootstrapCount{}
			pump := NewPump(Config{
				Lifecycle:  bootstrap,
				HTTPClient: defaultH2CClient(),
			}, nil, installer)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			err := pump.session(ctx, server.URL)
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("incompatible format error = %v, want FailedPrecondition", err)
			}
			// Only a compatible handshake can bootstrap in these failed installs.
			if bootstrap.count != tc.wantSubscribes {
				t.Fatalf("bootstrap observations = %d, want %d", bootstrap.count, tc.wantSubscribes)
			}
			if got := installer.installCount(); got != 0 {
				t.Fatalf("installer calls = %d, want 0 before mutation", got)
			}
			subscribes, snapshots := peer.requests()
			if len(subscribes) != tc.wantSubscribes {
				t.Fatalf("Subscribe calls = %d, want %d", len(subscribes), tc.wantSubscribes)
			}
			if len(snapshots) != tc.wantSnapshots {
				t.Fatalf("Snapshot calls = %d, want %d", len(snapshots), tc.wantSnapshots)
			}
		})
	}
}

func TestPumpLogsNonfatalSearchIndexCompletionFailure(t *testing.T) {
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		header:            &pb.SnapshotHeader{Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1},
		gapFirstSubscribe: true,
	}
	server := startInstallerTestPeer(t, peer)
	installer := &scriptedSnapshotInstaller{
		required:       pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		searchIndexErr: errors.New("index rebuild failed"),
	}
	var logs bytes.Buffer
	pump := NewPump(Config{
		HTTPClient: defaultH2CClient(),
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	}, nil, installer)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := pump.session(ctx, server.URL); err != nil {
		t.Fatalf("session with incomplete search index: %v", err)
	}
	if !strings.Contains(logs.String(), "snapshot rebuilt graph but search index remains incomplete") {
		t.Fatalf("nonfatal search-index failure was not logged: %s", logs.String())
	}
}

type incompatibleSnapshotHeaderPeer struct {
	graphv1connect.UnimplementedLanternReplicationServiceHandler
	format pb.SnapshotFormat
}

func (p *incompatibleSnapshotHeaderPeer) Snapshot(_ context.Context, _ *connect.Request[pb.SnapshotRequest], stream *connect.ServerStream[pb.SnapshotResponse]) error {
	return stream.Send(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{
		Header: &pb.SnapshotHeader{Format: p.format},
	}})
}

type recoveryRecordingApplier struct {
	recordingApplier
	begins int
}

func (r *recoveryRecordingApplier) BeginSearchIndexRecovery()          { r.begins++ }
func (r *recoveryRecordingApplier) CompleteSearchIndexRecovery() error { return nil }

func TestSnapshotFormatMismatchKeepsSearchIndexReady(t *testing.T) {
	for _, format := range []pb.SnapshotFormat{
		pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		pb.SnapshotFormat(2),
		pb.SnapshotFormat(99),
	} {
		t.Run(format.String(), func(t *testing.T) {
			peer := &incompatibleSnapshotHeaderPeer{format: format}
			mux := http.NewServeMux()
			mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(peer))
			srv := httptest.NewUnstartedServer(mux)
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			srv.Config.Protocols = protocols
			srv.Start()
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			snap := &recoveryRecordingApplier{}
			pump := NewPump(Config{HTTPClient: defaultH2CClient()}, nil, testGraphOnlySnapshotInstaller(t, nil, snap))
			if _, err := pump.snapshot(ctx, srv.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("pump Snapshot mismatch = %v", err)
			}
			if snap.begins != 0 {
				t.Fatalf("pump marked search index incomplete %d times", snap.begins)
			}
			anti := NewAntiEntropy(AntiEntropyConfig{HTTPClient: defaultH2CClient()}, nil, nil, testGraphOnlySnapshotInstaller(t, nil, snap))
			if err := anti.snapshotFrom(ctx, srv.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("anti-entropy Snapshot mismatch = %v", err)
			}
			if snap.begins != 0 {
				t.Fatalf("anti-entropy marked search index incomplete %d times", snap.begins)
			}
		})
	}
}

type rawSnapshotEnvelope struct {
	payload    []byte
	compressed bool
}

func startRawSnapshotH2CServer(
	t *testing.T,
	envelopes []rawSnapshotEnvelope,
) *httptest.Server {
	t.Helper()
	var body bytes.Buffer
	compressed := false
	for _, envelope := range envelopes {
		payload := envelope.payload
		flag := byte(0)
		if envelope.compressed {
			compressed = true
			var zipped bytes.Buffer
			writer := gzip.NewWriter(&zipped)
			if _, err := writer.Write(payload); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			payload = zipped.Bytes()
			flag = 1
		}
		var prefix [5]byte
		prefix[0] = flag
		binary.BigEndian.PutUint32(prefix[1:], uint32(len(payload)))
		body.Write(prefix[:])
		body.Write(payload)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != graphv1connect.LanternReplicationServiceSnapshotProcedure {
			http.NotFound(w, request)
			return
		}
		w.Header().Set("Content-Type", "application/connect+proto")
		if compressed {
			w.Header().Set("Connect-Content-Encoding", "gzip")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body.Bytes())
	})
	server := httptest.NewUnstartedServer(handler)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server.Config.Protocols = protocols
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func marshalSnapshotTransportFrame(t *testing.T, frame *pb.SnapshotResponse) []byte {
	t.Helper()
	payload, err := proto.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestSnapshotTransportLimitsFollowExplicitSpoolQuota(t *testing.T) {
	if limits, bounded, err := snapshotTransportLimitsFor(
		NewGraphOnlySnapshotInstaller(nil, nil),
	); err == nil || bounded {
		t.Fatalf("unconfigured graph-only transport silently selected limits: (%+v, %t, %v)", limits, bounded, err)
	}
	for _, size := range []struct {
		name  string
		disk  uint64
		frame int
	}{
		{name: "explicit ordinary quota", disk: 128 << 20, frame: 32 << 20},
		{name: "disk exceeds old transport ceiling", disk: (512 << 20) + 1, frame: 32 << 20},
		{name: "frame exceeds old hard ceiling", disk: 1 << 30, frame: (32 << 20) + 1},
	} {
		t.Run(size.name, func(t *testing.T) {
			config := testGraphSnapshotSpoolConfig(t)
			config.MaxDiskBytes, config.MaxFrameBytes = size.disk, size.frame
			if err := config.Validate(); err != nil {
				t.Fatalf("explicit bounded spool configuration rejected without reading payload: %v", err)
			}
			installer := NewGraphOnlySnapshotInstaller(nil, nil, config)
			limits, bounded, err := snapshotTransportLimitsFor(installer)
			want := SnapshotTransportLimits{MaxFrameBytes: size.frame, MaxStreamBytes: size.disk}
			if err != nil || !bounded || limits != want {
				t.Fatalf("spool quota and transport limits differ: (%+v, %t, %v), want %+v", limits, bounded, err, want)
			}
			// Constructing the Connect client must accept the same explicit
			// limits. It neither sends a request nor allocates a quota-sized body.
			if _, _, err := newSnapshotClient(defaultH2CClient(), "http://snapshot.invalid", installer, false); err != nil {
				t.Fatalf("Snapshot client retained an obsolete hard ceiling: %v", err)
			}
		})
	}

	valid := &scriptedSnapshotInstaller{
		required: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		transport: SnapshotTransportLimits{
			MaxFrameBytes:  8 << 20,
			MaxStreamBytes: 512 << 20,
		},
	}
	if limits, bounded, err := snapshotTransportLimitsFor(valid); err != nil ||
		!bounded || limits != valid.transport {
		t.Fatalf("receipt transport limits = (%+v, %t, %v), want %+v", limits, bounded, err, valid.transport)
	}

	for _, limits := range []SnapshotTransportLimits{
		{MaxFrameBytes: -1, MaxStreamBytes: 1},
		{MaxFrameBytes: 0, MaxStreamBytes: 1},
		{MaxFrameBytes: 1, MaxStreamBytes: 0},
		{MaxFrameBytes: 1, MaxStreamBytes: uint64(math.MaxInt64) + 1},
	} {
		installer := &scriptedSnapshotInstaller{
			required:  pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			transport: limits,
		}
		if _, bounded, err := snapshotTransportLimitsFor(installer); err == nil || bounded {
			t.Fatalf("invalid receipt transport limits %+v = bounded %t, err %v", limits, bounded, err)
		}
	}
}

func TestGraphOnlySnapshotWithoutSpoolConfigurationRejectsBeforeReceive(t *testing.T) {
	for _, supplied := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing configuration", true: "empty configuration"}[supplied], func(t *testing.T) {
			var events []string
			apply := &snapshotLifecycleMutationApplier{events: &events}
			graph := &snapshotLifecycleGraph{events: &events}
			installer := NewGraphOnlySnapshotInstaller(apply, graph)
			if supplied {
				installer = NewGraphOnlySnapshotInstaller(apply, graph, GraphSnapshotSpoolConfig{})
			}
			stream := &snapshotSliceStream{frames: graphInstallerLifecycleFrames()}
			if _, err := installSnapshot(t.Context(), installer, stream); err == nil || stream.next != 0 || len(events) != 0 || len(apply.finishes) != 0 {
				t.Fatalf("unconfigured spool consumed source input or touched live state: receives=%d events=%v finishes=%v err=%v", stream.next, events, apply.finishes, err)
			}
		})
	}
}

func TestSnapshotClientsEnforceTransportLimitsBeforeInstall(t *testing.T) {
	header := marshalSnapshotTransportFrame(t, &pb.SnapshotResponse{
		Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
			Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		}},
	})
	oversized := marshalSnapshotTransportFrame(t, &pb.SnapshotResponse{
		Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
			Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			CutoffSeqPerOrigin: map[string]uint64{
				strings.Repeat("x", 512): 1,
			},
		}},
	})
	duplicate := bytes.Repeat(header, 64)

	tests := []struct {
		name      string
		envelopes []rawSnapshotEnvelope
		limits    SnapshotTransportLimits
		wantCode  connect.Code
		wantText  string
	}{
		{
			name:      "oversized",
			envelopes: []rawSnapshotEnvelope{{payload: oversized}},
			limits: SnapshotTransportLimits{
				MaxFrameBytes: 64, MaxStreamBytes: 1 << 20,
			},
			wantCode: connect.CodeResourceExhausted,
			wantText: "larger than configured max",
		},
		{
			name:      "compressed oversized",
			envelopes: []rawSnapshotEnvelope{{payload: oversized, compressed: true}},
			limits: SnapshotTransportLimits{
				MaxFrameBytes: 64, MaxStreamBytes: 1 << 20,
			},
			wantCode: connect.CodeResourceExhausted,
			wantText: "larger than configured max",
		},
		{
			name: "duplicate known field transport budget",
			envelopes: []rawSnapshotEnvelope{
				{payload: header},
				{payload: duplicate},
			},
			limits: SnapshotTransportLimits{
				MaxFrameBytes:  len(duplicate),
				MaxStreamBytes: uint64(len(header) + len(duplicate) - 1),
			},
			wantCode: connect.CodeInvalidArgument,
			wantText: "exceeds remaining stream budget",
		},
	}
	for _, test := range tests {
		for _, driver := range []string{"pump", "anti-entropy"} {
			t.Run(test.name+"/"+driver, func(t *testing.T) {
				server := startRawSnapshotH2CServer(t, test.envelopes)
				installer := &scriptedSnapshotInstaller{
					required:  pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
					transport: test.limits,
				}
				receiver := NewPeerSnapshotReceiver(installer)
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()

				var err error
				switch driver {
				case "pump":
					pump := NewPump(Config{
						HTTPClient: defaultH2CClient(),
					}, nil, receiver)
					_, err = pump.snapshot(ctx, server.URL)
				case "anti-entropy":
					driver := NewAntiEntropy(AntiEntropyConfig{
						HTTPClient: defaultH2CClient(),
					}, nil, nil, receiver)
					err = driver.snapshotFrom(ctx, server.URL)
				}
				if err == nil {
					t.Fatal("malicious Snapshot transport succeeded")
				}
				if connect.CodeOf(err) != test.wantCode ||
					!strings.Contains(err.Error(), test.wantText) {
					t.Fatalf(
						"malicious Snapshot transport = %v, want %v containing %q",
						err,
						test.wantCode,
						test.wantText,
					)
				}
				if got := installer.installCount(); got != 0 {
					t.Fatalf("installer published %d candidates after transport rejection", got)
				}
			})
		}
	}
}

// recordingApplier records which SnapshotApplier seam each snapshot edge
// re-apply routed to, so applySnapshotEdge's LWW-vs-G-Set routing can be
// asserted in isolation.
type recordingApplier struct {
	putEdges                 []recordedEdge
	derivedEdges             []recordedEdge
	addEdges                 []recordedEdge
	vertexBarrier            []recordedVertexBarrier
	edgeBarrier              []recordedEdge
	contributionTombstoneErr error
}

type recordedVertexBarrier struct {
	key string
	ts  hlc.Timestamp
}

type recordedEdge struct {
	tail, head string
	weight     float32
	cid        graphcache.ContribID
	expiration time.Time
	ts         hlc.Timestamp
}

func (r *recordingApplier) PutVertexWithExpirationHLC(string, *pb.Vertex, time.Time, hlc.Timestamp) bool {
	return true
}

func (r *recordingApplier) AddEdgeWithExpirationContribHLC(tail, head string, weight float32, expiration time.Time, cid graphcache.ContribID, ts hlc.Timestamp) bool {
	r.addEdges = append(r.addEdges, recordedEdge{tail: tail, head: head, weight: weight, expiration: expiration, cid: cid, ts: ts})
	return true
}

func (r *recordingApplier) PutEdgeWithExpirationHLC(tail, head string, weight float32, expiration time.Time, ts hlc.Timestamp) bool {
	r.putEdges = append(r.putEdges, recordedEdge{tail: tail, head: head, weight: weight, expiration: expiration, ts: ts})
	return true
}

func (r *recordingApplier) PutEdgeDerivedAggregateWithExpirationHLC(tail, head string, weight float32, expiration time.Time, ts hlc.Timestamp) bool {
	r.derivedEdges = append(r.derivedEdges, recordedEdge{tail: tail, head: head, weight: weight, expiration: expiration, ts: ts})
	return true
}

func (r *recordingApplier) ApplyVertexCausalBarrierHLC(key string, ts hlc.Timestamp) bool {
	r.vertexBarrier = append(r.vertexBarrier, recordedVertexBarrier{key: key, ts: ts})
	return true
}

func (r *recordingApplier) ApplyEdgeCausalBarrierHLC(tail, head string, ts hlc.Timestamp) bool {
	r.edgeBarrier = append(r.edgeBarrier, recordedEdge{tail: tail, head: head, ts: ts})
	return true
}

func (r *recordingApplier) ApplySnapshotVertexTombstoneHLC(string, hlc.Timestamp, time.Time)       {}
func (r *recordingApplier) ApplySnapshotEdgeTombstoneHLC(string, string, hlc.Timestamp, time.Time) {}
func (r *recordingApplier) ApplySnapshotEdgeContributionTombstoneHLC(graphcache.EdgeContributionKey[string], hlc.Timestamp, time.Time) error {
	return r.contributionTombstoneErr
}

type snapshotLifecycleMutationApplier struct {
	events            *[]string
	beginErr          error
	watermarkErr      error
	finishErr         error
	finishes          []bool
	finishRequests    []bool
	checkedBegins     int
	uncheckedBegins   int
	boundaryChecks    int
	releases          int
	beforeBeginCheck  func()
	beforeFinishCheck func()
	cutoffs           map[string]uint64
	watermarkHLC      hlc.Timestamp
}

func (*snapshotLifecycleMutationApplier) ApplyMutation(context.Context, *pb.Mutation) error {
	return nil
}

func (a *snapshotLifecycleMutationApplier) BeginSnapshotInstall() (func(bool), error) {
	a.uncheckedBegins++
	finish, err := a.BeginSnapshotInstallChecked(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	return func(verified bool) { _ = finish(verified) }, nil
}

func (a *snapshotLifecycleMutationApplier) BeginSnapshotInstallChecked(ctx context.Context, check func() error) (func(bool) error, error) {
	a.checkedBegins++
	*a.events = append(*a.events, "begin")
	checkBoundary := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if check != nil {
			a.boundaryChecks++
			if err := check(); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if a.beforeBeginCheck != nil {
		a.beforeBeginCheck()
	}
	if err := checkBoundary(); err != nil {
		return nil, err
	}
	if a.beginErr != nil {
		return nil, a.beginErr
	}
	released := false
	return func(verified bool) error {
		a.finishRequests = append(a.finishRequests, verified)
		if released {
			return errors.New("test Snapshot install already finished")
		}
		released = true
		a.releases++
		if verified {
			if a.beforeFinishCheck != nil {
				a.beforeFinishCheck()
			}
			finishErr := checkBoundary()
			if finishErr == nil {
				finishErr = a.finishErr
			}
			if finishErr != nil {
				a.finishes = append(a.finishes, false)
				*a.events = append(*a.events, "finish:false")
				return finishErr
			}
		}
		a.finishes = append(a.finishes, verified)
		if verified {
			*a.events = append(*a.events, "finish:true")
			return nil
		}
		*a.events = append(*a.events, "finish:false")
		return nil
	}, nil
}

func (a *snapshotLifecycleMutationApplier) ApplySnapshotWatermarks(
	cutoffs map[string]uint64,
	ts hlc.Timestamp,
) error {
	*a.events = append(*a.events, "watermark")
	a.cutoffs = make(map[string]uint64, len(cutoffs))
	for origin, seq := range cutoffs {
		a.cutoffs[origin] = seq
	}
	a.watermarkHLC = ts
	return a.watermarkErr
}

type snapshotLifecycleGraph struct {
	recordingApplier
	events      *[]string
	completeErr error
}

func (g *snapshotLifecycleGraph) PutVertexWithExpirationHLC(
	string,
	*pb.Vertex,
	time.Time,
	hlc.Timestamp,
) bool {
	*g.events = append(*g.events, "vertex")
	return true
}

func (g *snapshotLifecycleGraph) BeginSearchIndexRecovery() {
	*g.events = append(*g.events, "search-begin")
}

func (g *snapshotLifecycleGraph) CompleteSearchIndexRecovery() error {
	*g.events = append(*g.events, "search-complete")
	return g.completeErr
}

type snapshotSliceStream struct {
	frames  []*pb.SnapshotResponse
	next    int
	current *pb.SnapshotResponse
	err     error
}

func (s *snapshotSliceStream) Receive() bool {
	if s.next == len(s.frames) {
		s.current = nil
		return false
	}
	s.current = s.frames[s.next]
	s.next++
	return true
}

func (s *snapshotSliceStream) Msg() *pb.SnapshotResponse {
	return s.current
}

func (s *snapshotSliceStream) Err() error {
	return s.err
}

func graphInstallerLifecycleFrames() []*pb.SnapshotResponse {
	return []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
			Format:             pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
			CutoffSeqPerOrigin: map[string]uint64{"origin-a": 7},
			CutoffLocalSeq:     20,
			CutoffHlc: &pb.HLCTimestamp{
				WallNs: 30,
				NodeId: append([]byte{1}, make([]byte, 15)...),
			},
		}}},
		{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{
			Vertex: &pb.Vertex{Key: "installed"},
		}}},
		{Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{
			VertexCount: 1,
		}}},
	}
}

func graphContributionTombstoneFrames() []*pb.SnapshotResponse {
	origin := hlc.NodeID{0x41}
	now := time.Now().UTC()
	stamp := func(wall int64) *pb.HLCTimestamp {
		return &pb.HLCTimestamp{WallNs: wall, NodeId: append([]byte(nil), origin[:]...)}
	}
	deadline := now.Add(2 * time.Hour)
	deleted := graphcache.ContribID{0x21}
	live := graphcache.ContribID{0x22}
	return []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
			Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
			CutoffSeqPerOrigin: map[string]uint64{
				hex.EncodeToString(origin[:]): 7,
			},
			CutoffHlc: stamp(now.UnixNano() + 1),
		}}},
		{Entry: &pb.SnapshotResponse_EdgeContributionTombstone{
			EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{
				Tail: "tail", Head: "head", ContribId: deleted[:],
				Hlc: stamp(now.UnixNano()), Expiration: timestamppb.New(deadline),
			},
		}},
		{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{
			Vertex: &pb.Vertex{Key: "head", Value: &pb.Vertex_Nil{Nil: true}},
		}}},
		{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{
			Vertex: &pb.Vertex{Key: "tail", Value: &pb.Vertex_Nil{Nil: true}},
		}}},
		{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
			Tail: "tail", Head: "head",
			Contributions: []*pb.SnapshotEdgeContribution{{
				Weight: 3, ContribId: live[:],
				Hlc:        stamp(now.UnixNano() + 1),
				Expiration: timestamppb.New(deadline.Add(-time.Hour)),
			}},
		}}},
		{Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{
			VertexCount: 2, EdgeCount: 1, EdgeContributionTombstoneCount: 1,
		}}},
	}
}

func TestGraphOnlySnapshotInstallerPreservesContributionRemoval(t *testing.T) {
	frames := graphContributionTombstoneFrames()
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	var events []string
	applier := &snapshotLifecycleMutationApplier{events: &events}
	result, err := installSnapshot(t.Context(),
		testGraphOnlySnapshotInstaller(t, applier, cache),
		&snapshotSliceStream{frames: frames},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.Graph.EdgeContributionTombstones != 1 ||
		result.Graph.Vertices != 2 || result.Graph.Edges != 1 ||
		len(applier.finishes) != 1 || !applier.finishes[0] {
		t.Fatalf("verified Snapshot counts = %+v", result.Graph)
	}
	marker := frames[1].GetEdgeContributionTombstone()
	var id graphcache.ContribID
	copy(id[:], marker.GetContribId())
	tombstones := cache.SnapshotReplication().Tombstones.EdgeContributions
	if len(tombstones) != 1 ||
		tombstones[0].EdgeContributionKey != (graphcache.EdgeContributionKey[string]{
			Tail: "tail", Head: "head", ContribID: id,
		}) ||
		!tombstones[0].Expiration.Equal(marker.GetExpiration().AsTime()) {
		t.Fatalf("absolute D4 floor was not installed: %+v", tombstones)
	}
	edge := frames[4].GetEdge()
	if weight, expiration, ok := cache.GetEdgeDetail("tail", "head"); !ok || weight != 3 ||
		!expiration.Equal(edge.GetContributions()[0].GetExpiration().AsTime()) ||
		expiration.Equal(tombstones[0].Expiration) {
		t.Fatalf("live edge confused D4 deadline with data expiration: weight=%v, expiration=%v, live=%t", weight, expiration, ok)
	}
	if cache.AddEdgeWithExpirationContribHLC(
		"tail", "head", 99, time.Now().Add(time.Hour), id,
		hlc.Timestamp{WallNs: marker.GetHlc().GetWallNs() + 100, NodeID: tombstones[0].HLC.NodeID},
	) {
		t.Fatal("later replay resurrected an explicitly removed contribution")
	}
	if weight, _, _ := cache.GetEdgeDetail("tail", "head"); weight != 3 {
		t.Fatalf("rejected Add changed surviving edge weight: %v", weight)
	}
}

func TestGraphOnlySnapshotInstallerRejectsInvalidContributionRemoval(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([]*pb.SnapshotResponse) []*pb.SnapshotResponse
		want   string
	}{
		{"missing ID", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1].GetEdgeContributionTombstone().ContribId = nil
			return frames
		}, "ContribID length"},
		{"zero ID", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1].GetEdgeContributionTombstone().ContribId = make([]byte, 24)
			return frames
		}, "zero edge contribution tombstone ContribID"},
		{"absent origin", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().CutoffSeqPerOrigin = nil
			return frames
		}, "unknown origin"},
		{"beyond cutoff", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1].GetEdgeContributionTombstone().Hlc.WallNs += 2
			return frames
		}, "causal cutoff"},
		{"missing deadline", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1].GetEdgeContributionTombstone().Expiration = nil
			return frames
		}, "invalid Delete tombstone expiration"},
		{"duplicate identity", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			copyOfMarker := proto.Clone(frames[1]).(*pb.SnapshotResponse)
			frames[len(frames)-1].GetFooter().EdgeContributionTombstoneCount++
			return slices.Insert(frames, 2, copyOfMarker)
		}, "duplicate edge contribution tombstone"},
		{"overlap with later live Add", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[4].GetEdge().Contributions[0].ContribId = append([]byte(nil), frames[1].GetEdgeContributionTombstone().GetContribId()...)
			return frames
		}, "live edge Add and contribution tombstone overlap"},
		{"duplicate live Add in one Edge frame", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			edge := frames[4].GetEdge()
			edge.Contributions = append(edge.Contributions, proto.Clone(edge.Contributions[0]).(*pb.SnapshotEdgeContribution))
			return frames
		}, "duplicate live edge contribution"},
		{"duplicate live Add in derived Edge", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			edge := frames[4].GetEdge()
			add := edge.Contributions[0]
			edge.Contributions = nil
			edge.DerivedAggregate = &pb.SnapshotEdgeDerivedAggregate{
				Weight: float32(math.Inf(1)),
				Adds:   []*pb.SnapshotEdgeContribution{add, proto.Clone(add).(*pb.SnapshotEdgeContribution)},
			}
			return frames
		}, "duplicate live edge contribution"},
		{"footer count mismatch", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[len(frames)-1].GetFooter().EdgeContributionTombstoneCount++
			return frames
		}, "footer count mismatch"},
		{"tombstone after live vertex", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1], frames[2] = frames[2], frames[1]
			return frames
		}, "out-of-order edge contribution tombstone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := tc.change(graphContributionTombstoneFrames())
			var events []string
			applier := &snapshotLifecycleMutationApplier{events: &events}
			cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
			before := cache.SnapshotReplication()
			_, err := installSnapshot(t.Context(),
				testGraphOnlySnapshotInstaller(t, applier, cache),
				&snapshotSliceStream{frames: frames},
			)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("malformed Snapshot = %v, want %q", err, tc.want)
			}
			if len(events) != 0 || len(applier.finishes) != 0 || applier.cutoffs != nil ||
				applier.watermarkHLC != (hlc.Timestamp{}) || !reflect.DeepEqual(cache.SnapshotReplication(), before) {
				t.Fatalf("invalid Snapshot changed graph, tombstones or install lifecycle before validation: events=%v applier=%+v", events, applier)
			}
		})
	}

	var events []string
	applier := &snapshotLifecycleMutationApplier{events: &events}
	snap := &recordingApplier{contributionTombstoneErr: errors.New("injected cache failure")}
	_, err := installSnapshot(t.Context(), testGraphOnlySnapshotInstaller(t, applier, snap),
		&snapshotSliceStream{frames: graphContributionTombstoneFrames()})
	if err == nil || !strings.Contains(err.Error(), "injected cache failure") ||
		len(applier.finishes) != 1 || applier.finishes[0] || applier.cutoffs != nil {
		t.Fatalf("failed tombstone apply completed Snapshot: err=%v, applier=%+v", err, applier)
	}
}

func TestGraphOnlySnapshotInstallerLifecycle(t *testing.T) {
	t.Run("complete publishes watermarks before verified finish", func(t *testing.T) {
		var events []string
		apply := &snapshotLifecycleMutationApplier{events: &events}
		graph := &snapshotLifecycleGraph{events: &events}
		frames := graphInstallerLifecycleFrames()

		result, err := installSnapshot(
			context.Background(),
			testGraphOnlySnapshotInstaller(t, apply, graph),
			&snapshotSliceStream{frames: frames},
		)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := strings.Join(events, ","), "begin,search-begin,vertex,search-complete,watermark,finish:true"; got != want {
			t.Fatalf("lifecycle = %q, want %q", got, want)
		}
		if len(apply.finishes) != 1 || !apply.finishes[0] {
			t.Fatalf("finish calls = %v, want [true]", apply.finishes)
		}
		if apply.cutoffs["origin-a"] != 7 || apply.watermarkHLC.WallNs != 30 {
			t.Fatalf("published watermark = (%v, %+v)", apply.cutoffs, apply.watermarkHLC)
		}
		if result.Graph.Vertices != 1 || result.Graph.Edges != 0 {
			t.Fatalf("graph counts = %+v", result.Graph)
		}
		if result.Header == frames[0].GetHeader() || result.Header.GetCutoffLocalSeq() != 20 {
			t.Fatalf("result header is not an owned clone: %+v", result.Header)
		}
		frames[0].GetHeader().CutoffLocalSeq = 99
		if result.Header.GetCutoffLocalSeq() != 20 {
			t.Fatalf("result header changed with stream header: %+v", result.Header)
		}
	})

	t.Run("search completion failure is nonfatal", func(t *testing.T) {
		var events []string
		indexErr := errors.New("index incomplete")
		apply := &snapshotLifecycleMutationApplier{events: &events}
		graph := &snapshotLifecycleGraph{events: &events, completeErr: indexErr}

		result, err := installSnapshot(
			context.Background(),
			testGraphOnlySnapshotInstaller(t, apply, graph),
			&snapshotSliceStream{frames: graphInstallerLifecycleFrames()},
		)
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(result.searchIndexErr, indexErr) {
			t.Fatalf("search completion result = %v, want %v", result.searchIndexErr, indexErr)
		}
		if len(apply.finishes) != 1 || !apply.finishes[0] {
			t.Fatalf("finish calls = %v, want [true]", apply.finishes)
		}
		if got := strings.Join(events, ","); !strings.HasSuffix(got, "search-complete,watermark,finish:true") {
			t.Fatalf("nonfatal lifecycle = %q", got)
		}
	})

	for _, tc := range []struct {
		name         string
		change       func([]*pb.SnapshotResponse) []*pb.SnapshotResponse
		streamErr    error
		watermarkErr error
	}{
		{
			name: "missing footer",
			change: func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
				return frames[:len(frames)-1]
			},
		},
		{
			name: "footer count mismatch",
			change: func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
				frames[len(frames)-1].GetFooter().VertexCount = 2
				return frames
			},
		},
		{
			name:      "receive failure",
			change:    func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse { return frames },
			streamErr: errors.New("receive failed"),
		},
		{
			name:         "watermark publication failure",
			change:       func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse { return frames },
			watermarkErr: errors.New("watermark failed"),
		},
	} {
		t.Run(tc.name+" finishes incomplete", func(t *testing.T) {
			var events []string
			apply := &snapshotLifecycleMutationApplier{
				events: &events, watermarkErr: tc.watermarkErr,
			}
			graph := &snapshotLifecycleGraph{events: &events}
			_, err := installSnapshot(
				context.Background(),
				testGraphOnlySnapshotInstaller(t, apply, graph),
				&snapshotSliceStream{
					frames: tc.change(graphInstallerLifecycleFrames()),
					err:    tc.streamErr,
				},
			)
			if err == nil {
				t.Fatal("incomplete install succeeded")
			}
			if tc.watermarkErr == nil {
				if len(events) != 0 || len(apply.finishes) != 0 || apply.cutoffs != nil ||
					apply.watermarkHLC != (hlc.Timestamp{}) || len(graph.putEdges) != 0 || len(graph.addEdges) != 0 || len(graph.derivedEdges) != 0 {
					t.Fatalf("invalid or truncated input caused install, graph, index or watermark effects: events=%v finishes=%v graph=%+v cutoffs=%v", events, apply.finishes, graph, apply.cutoffs)
				}
				return
			}
			if len(apply.finishes) != 1 || apply.finishes[0] {
				t.Fatalf("finish calls = %v, want [false]", apply.finishes)
			}
			var failure *snapshotInstallError
			if !errors.As(err, &failure) || failure.diagnostic.phase != "watermarks" || !failure.diagnostic.liveStarted {
				t.Fatalf("watermark failure diagnostic changed boundary: %v", err)
			}
			if got := events[len(events)-1]; got != "finish:false" {
				t.Fatalf("final lifecycle event = %q, want finish:false; all=%v", got, events)
			}
		})
	}

	t.Run("admission failure does not start index recovery", func(t *testing.T) {
		var events []string
		apply := &snapshotLifecycleMutationApplier{
			events: &events, beginErr: errors.New("install busy"),
		}
		graph := &snapshotLifecycleGraph{events: &events}
		_, err := installSnapshot(
			context.Background(),
			testGraphOnlySnapshotInstaller(t, apply, graph),
			&snapshotSliceStream{frames: graphInstallerLifecycleFrames()},
		)
		if err == nil {
			t.Fatal("admission failure succeeded")
		}
		if got := strings.Join(events, ","); got != "begin" {
			t.Fatalf("admission lifecycle = %q, want begin only", got)
		}
		if len(apply.finishes) != 0 {
			t.Fatalf("finish called without admission: %v", apply.finishes)
		}
	})
}

type uncheckedSnapshotInstallTestApplier struct {
	acceptingMutationApplier
	begins int
}

func (a *uncheckedSnapshotInstallTestApplier) BeginSnapshotInstall() (func(bool), error) {
	a.begins++
	return func(bool) {}, nil
}

func TestBeginSnapshotInstallRequiresCheckedPublicationGuard(t *testing.T) {
	legacy := &uncheckedSnapshotInstallTestApplier{}
	if finish, err := beginSnapshotInstall(t.Context(), legacy); err == nil || finish != nil || legacy.begins != 0 {
		t.Fatalf("unchecked guard was invoked as a publication authority: begins=%d finish=%t err=%v", legacy.begins, finish != nil, err)
	}
	// Narrow graph-mechanism fakes without any lifecycle contract keep the
	// existing no-guard path. A declared, unsafe lifecycle is rejected above.
	if finish, err := beginSnapshotInstall(t.Context(), acceptingMutationApplier{}); err != nil || finish != nil {
		t.Fatalf("no-lifecycle fake unexpectedly required a publication guard: finish=%t err=%v", finish != nil, err)
	}
}

func TestGraphOnlySnapshotInstallerCheckedPublicationBoundaryFailures(t *testing.T) {
	for _, boundary := range []string{"checked begin rejection", "checked begin cancellation", "checked finish error", "checked finish cancellation", "checked success"} {
		t.Run(boundary, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var events []string
			apply := &snapshotLifecycleMutationApplier{events: &events}
			graph := &snapshotLifecycleGraph{events: &events}
			var want error
			switch boundary {
			case "checked begin rejection":
				want = errors.New("controlled checked begin rejection")
				apply.beginErr = want
			case "checked begin cancellation":
				want = context.Canceled
				apply.beforeBeginCheck = cancel
			case "checked finish error":
				want = errors.New("controlled checked finish rejection")
				apply.finishErr = want
			case "checked finish cancellation":
				want = context.Canceled
				apply.beforeFinishCheck = cancel
			}
			result, err := installSnapshot(ctx, testGraphOnlySnapshotInstaller(t, apply, graph),
				&snapshotSliceStream{frames: graphInstallerLifecycleFrames()})
			if !errors.Is(err, want) || apply.checkedBegins != 1 || apply.uncheckedBegins != 0 {
				t.Fatalf("checked boundary error or dispatch changed: checked=%d unchecked=%d err=%v want=%v", apply.checkedBegins, apply.uncheckedBegins, err, want)
			}
			if strings.HasPrefix(boundary, "checked begin") {
				if strings.Join(events, ",") != "begin" || len(apply.finishRequests) != 0 || len(apply.finishes) != 0 || apply.releases != 0 || apply.cutoffs != nil {
					t.Fatalf("rejected checked begin changed live state or released an unowned guard: events=%v requests=%v outcomes=%v releases=%d cutoffs=%v", events, apply.finishRequests, apply.finishes, apply.releases, apply.cutoffs)
				}
			} else {
				// Even an error-returning finish owns guard release. A later
				// deferred finish(false) would be a second call, not cleanup.
				if len(apply.finishRequests) != 1 || !apply.finishRequests[0] || apply.releases != 1 || len(apply.finishes) != 1 || apply.cutoffs["origin-a"] != 7 {
					t.Fatalf("checked finish did not release exactly once after watermarks: events=%v requests=%v outcomes=%v releases=%d cutoffs=%v", events, apply.finishRequests, apply.finishes, apply.releases, apply.cutoffs)
				}
				if want == nil {
					if !apply.finishes[0] || apply.boundaryChecks != 2 || result.Graph.Vertices != 1 {
						t.Fatalf("successful install omitted original boundary checks: checks=%d result=%+v finishes=%v", apply.boundaryChecks, result, apply.finishes)
					}
				} else if apply.finishes[0] || strings.Contains(strings.Join(events, ","), "finish:true") {
					t.Fatalf("failed checked finish verified the candidate: events=%v finishes=%v", events, apply.finishes)
				}
			}
			if want != nil && (result.Header != nil || result.Graph != (SnapshotGraphCounts{})) {
				t.Fatalf("failed checked boundary returned a successful Snapshot result: %+v", result)
			}
			if want != nil {
				var failure *snapshotInstallError
				wantPhase := "verified_finish"
				if strings.HasPrefix(boundary, "checked begin") {
					wantPhase = "live_begin"
				}
				if !errors.As(err, &failure) || failure.diagnostic.phase != wantPhase || failure.diagnostic.liveStarted != (wantPhase == "verified_finish") {
					t.Fatalf("checked publication diagnostic changed boundary: err=%v detail=%+v", err, failure)
				}
			}
		})
	}
}

func TestGraphOnlySnapshotInstallerValidatesVertexTimes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*pb.Vertex)
	}{
		{"explicit Go-zero expiration", func(v *pb.Vertex) { v.Expiration = timestamppb.New(time.Time{}) }},
		{"invalid expiration", func(v *pb.Vertex) { v.Expiration = &timestamppb.Timestamp{Seconds: 253402300800} }},
		{"invalid value timestamp", func(v *pb.Vertex) {
			v.Value = &pb.Vertex_Timestamp{Timestamp: &timestamppb.Timestamp{Nanos: -1}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			frames := graphInstallerLifecycleFrames()
			tc.change(frames[1].GetVertex().GetVertex())
			_, err := installSnapshot(
				t.Context(),
				testGraphOnlySnapshotInstaller(t, &snapshotLifecycleMutationApplier{events: &events}, &snapshotLifecycleGraph{events: &events}),
				&snapshotSliceStream{frames: frames},
			)
			if err == nil || len(events) != 0 {
				t.Fatalf("invalid snapshot vertex = %v, events = %v", err, events)
			}
		})
	}
	frames := graphInstallerLifecycleFrames()
	preEpoch := time.Unix(-1, 500_000_000).UTC()
	frames[1].GetVertex().GetVertex().Value = &pb.Vertex_Timestamp{Timestamp: timestamppb.New(preEpoch)}
	var events []string
	if _, err := installSnapshot(
		t.Context(),
		testGraphOnlySnapshotInstaller(t, &snapshotLifecycleMutationApplier{events: &events}, &snapshotLifecycleGraph{events: &events}),
		&snapshotSliceStream{frames: frames},
	); err != nil {
		t.Fatalf("valid pre-epoch value timestamp was rejected: %v", err)
	}
}

func TestGraphOnlySnapshotInstallerRejectsNonFiniteEdgeBeforeApply(t *testing.T) {
	var events []string
	apply := &snapshotLifecycleMutationApplier{events: &events}
	graph := &snapshotLifecycleGraph{events: &events}
	frames := graphInstallerLifecycleFrames()
	footer := frames[len(frames)-1]
	footer.GetFooter().EdgeCount = 1
	frames = append(frames[:len(frames)-1], &pb.SnapshotResponse{
		Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
			Tail: "installed", Head: "installed",
			Contributions: []*pb.SnapshotEdgeContribution{
				{Weight: 1},
				{
					Weight: float32(math.Inf(1)), ContribId: append([]byte{1}, make([]byte, 23)...),
					Hlc: frames[0].GetHeader().GetCutoffHlc(),
				},
			},
		}},
	}, footer)
	_, err := installSnapshot(
		context.Background(),
		testGraphOnlySnapshotInstaller(t, apply, graph),
		&snapshotSliceStream{frames: frames},
	)
	if err == nil || !strings.Contains(err.Error(), "non-finite live edge contribution weight") {
		t.Fatalf("invalid Snapshot install = %v, want source contribution error", err)
	}
	if len(events) != 0 || len(graph.putEdges) != 0 || len(graph.addEdges) != 0 ||
		len(apply.finishes) != 0 || apply.cutoffs != nil || apply.watermarkHLC != (hlc.Timestamp{}) {
		t.Fatalf("invalid Snapshot caused install, graph, index or watermark effects: events=%v puts=%v adds=%v finishes=%v cutoffs=%v",
			events, graph.putEdges, graph.addEdges, apply.finishes, apply.cutoffs)
	}
}

func TestGraphOnlySnapshotInstallerDerivedAggregate(t *testing.T) {
	expiration := time.Now().Add(time.Hour)
	addExpiration := expiration.Add(-time.Minute)
	newFrames := func() []*pb.SnapshotResponse {
		frames := graphInstallerLifecycleFrames()
		frames[len(frames)-1].GetFooter().EdgeCount = 1
		edge := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
			Tail: "installed", Head: "installed",
			DerivedAggregate: &pb.SnapshotEdgeDerivedAggregate{
				Weight: float32(math.Inf(1)), Expiration: timestamppb.New(expiration),
				Adds: []*pb.SnapshotEdgeContribution{{
					Weight: 7, Expiration: timestamppb.New(addExpiration),
					ContribId: append([]byte{0x52}, make([]byte, 23)...),
					Hlc:       frames[0].GetHeader().GetCutoffHlc(),
				}},
			},
		}}}
		return append(frames[:len(frames)-1], edge, frames[len(frames)-1])
	}
	t.Run("base and independent Add route to separate replay paths", func(t *testing.T) {
		var events []string
		apply := &snapshotLifecycleMutationApplier{events: &events}
		graph := &snapshotLifecycleGraph{events: &events}
		result, err := installSnapshot(
			context.Background(), testGraphOnlySnapshotInstaller(t, apply, graph),
			&snapshotSliceStream{frames: newFrames()},
		)
		if err != nil {
			t.Fatal(err)
		}
		if result.Graph.Edges != 1 || len(graph.derivedEdges) != 1 || len(graph.addEdges) != 1 ||
			len(graph.putEdges) != 0 || len(apply.finishes) != 1 || !apply.finishes[0] ||
			!math.IsInf(float64(graph.derivedEdges[0].weight), 1) ||
			!graph.derivedEdges[0].expiration.Equal(expiration) ||
			graph.addEdges[0].weight != 7 ||
			!graph.addEdges[0].expiration.Equal(addExpiration) ||
			graph.addEdges[0].cid[0] != 0x52 || graph.addEdges[0].ts.WallNs != 30 {
			t.Fatalf("derived replay changed provenance or Add: graph=%+v, result=%+v, finish=%v",
				graph, result, apply.finishes)
		}
	})
	t.Run("malformed nested source cannot install even the base", func(t *testing.T) {
		var events []string
		apply := &snapshotLifecycleMutationApplier{events: &events}
		graph := &snapshotLifecycleGraph{events: &events}
		frames := newFrames()
		frames[2].GetEdge().GetDerivedAggregate().Adds[0].Weight = float32(math.NaN())
		_, err := installSnapshot(
			context.Background(), testGraphOnlySnapshotInstaller(t, apply, graph),
			&snapshotSliceStream{frames: frames},
		)
		if err == nil || !strings.Contains(err.Error(), "non-finite live edge contribution weight") ||
			len(events) != 0 || len(graph.derivedEdges) != 0 || len(graph.addEdges) != 0 || len(graph.putEdges) != 0 ||
			len(apply.finishes) != 0 || apply.cutoffs != nil || apply.watermarkHLC != (hlc.Timestamp{}) {
			t.Fatalf("malformed nested Add installed base or watermark: %v, graph=%+v, finish=%v, cutoffs=%v",
				err, graph, apply.finishes, apply.cutoffs)
		}
	})
	t.Run("duplicate edge frame cannot reclassify aggregate as source", func(t *testing.T) {
		var events []string
		apply := &snapshotLifecycleMutationApplier{events: &events}
		graph := &snapshotLifecycleGraph{events: &events}
		frames := newFrames()
		frames[len(frames)-1].GetFooter().EdgeCount = 2
		duplicate := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
			Tail: "installed", Head: "installed",
			Contributions: []*pb.SnapshotEdgeContribution{{Weight: 1}},
		}}}
		frames = append(frames[:len(frames)-1], duplicate, frames[len(frames)-1])
		_, err := installSnapshot(
			context.Background(), testGraphOnlySnapshotInstaller(t, apply, graph),
			&snapshotSliceStream{frames: frames},
		)
		if err == nil || !strings.Contains(err.Error(), "duplicate live edge frame") ||
			len(events) != 0 || len(graph.derivedEdges) != 0 || len(graph.addEdges) != 0 || len(graph.putEdges) != 0 ||
			len(apply.finishes) != 0 || apply.cutoffs != nil || apply.watermarkHLC != (hlc.Timestamp{}) {
			t.Fatalf("duplicate frame changed edge/watermark: %v, graph=%+v, finish=%v, cutoffs=%v",
				err, graph, apply.finishes, apply.cutoffs)
		}
	})
}

func TestApplySnapshotCausalBarriers(t *testing.T) {
	r := &recordingApplier{}
	ts := hlc.Timestamp{WallNs: 20, NodeID: hlc.NodeID{0x20}}
	r.ApplyVertexCausalBarrierHLC("barrier-vertex", ts)
	r.ApplyEdgeCausalBarrierHLC("barrier-tail", "barrier-head", ts)
	if len(r.addEdges) != 0 || len(r.putEdges) != 0 {
		t.Fatalf("barrier leaked into live apply seams: add=%d put=%d", len(r.addEdges), len(r.putEdges))
	}
	if len(r.vertexBarrier) != 1 || r.vertexBarrier[0].key != "barrier-vertex" || r.vertexBarrier[0].ts != ts {
		t.Fatalf("vertex barrier = %+v", r.vertexBarrier)
	}
	if len(r.edgeBarrier) != 1 {
		t.Fatalf("edge barrier count = %d, want 1", len(r.edgeBarrier))
	}
	got := r.edgeBarrier[0]
	if got.tail != "barrier-tail" || got.head != "barrier-head" || got.ts != ts {
		t.Fatalf("edge barrier = %+v", got)
	}
}

// TestApplySnapshotEdge pins the #735 fix: a Put-origin (LWW, zero ContribID)
// snapshot edge must be re-applied via PutEdgeWithExpirationHLC (idempotent
// overwrite), NOT AddEdgeWithExpirationContribHLC (which G-Set-appends and, for
// a zero cid, skips dedup — accumulating a fresh contribution on every repeated
// snapshot / anti-entropy re-sync and leaking heap). AddEdge-origin edges
// (non-zero ContribID) must keep the dedup-aware AddEdge path.
func TestApplySnapshotEdge(t *testing.T) {
	now := time.Now().Add(time.Hour)
	var ts hlc.Timestamp

	t.Run("zero contribID routes to Put across repeated re-applies", func(t *testing.T) {
		r := &recordingApplier{}
		var zero graphcache.ContribID
		// Re-apply the SAME zero-cid edge three times, simulating repeated
		// full snapshots (the anti-entropy storm in #735). Every pass must
		// route to PutEdge so the edge is overwritten, never appended.
		for i := 0; i < 3; i++ {
			applySnapshotEdge(r, "a", "b", 1.5, now, zero, ts)
		}
		if len(r.addEdges) != 0 {
			t.Fatalf("zero-cid edge routed to AddEdge %d time(s); want 0 (must use Put to stay idempotent)", len(r.addEdges))
		}
		if len(r.putEdges) != 3 {
			t.Fatalf("zero-cid edge routed to Put %d time(s); want 3", len(r.putEdges))
		}
	})

	t.Run("non-zero contribID routes to AddEdge", func(t *testing.T) {
		r := &recordingApplier{}
		var cid graphcache.ContribID
		cid[0] = 0x01 // non-zero origin byte => G-Set (AddEdge) contribution
		applySnapshotEdge(r, "a", "b", 1.5, now, cid, ts)
		if len(r.putEdges) != 0 {
			t.Fatalf("non-zero-cid edge routed to Put %d time(s); want 0", len(r.putEdges))
		}
		if len(r.addEdges) != 1 {
			t.Fatalf("non-zero-cid edge routed to AddEdge %d time(s); want 1", len(r.addEdges))
		}
		if r.addEdges[0].cid != cid {
			t.Fatalf("AddEdge got cid %v; want %v", r.addEdges[0].cid, cid)
		}
	})
}

func TestWalkSnapshotEdgeRows(t *testing.T) {
	snapshotEdgeRows := func(edge *pb.SnapshotEdge) ([]snapshotEdgeRow, error) {
		var rows []snapshotEdgeRow
		if err := walkSnapshotEdgeRows(edge, func(row snapshotEdgeRow) error {
			rows = append(rows, row)
			return nil
		}); err != nil {
			return nil, err
		}
		return rows, nil
	}
	stamp := func(wall int64) *pb.HLCTimestamp {
		return &pb.HLCTimestamp{WallNs: wall, NodeId: []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}}
	}
	id := make([]byte, len(graphcache.ContribID{}))
	id[0] = 1
	frame := func(addStamp *pb.HLCTimestamp) *pb.SnapshotEdge {
		return &pb.SnapshotEdge{
			Tail: "tail", Head: "head", Hlc: stamp(20),
			Contributions: []*pb.SnapshotEdgeContribution{
				{Weight: 5, Hlc: stamp(20)},
				{Weight: 3, ContribId: id, Hlc: addStamp},
			},
		}
	}
	rows, err := snapshotEdgeRows(frame(stamp(30)))
	if err != nil || len(rows) != 2 || rows[0].hlc.WallNs != 20 || rows[1].hlc.WallNs != 30 {
		t.Fatalf("valid mixed rows=%+v err=%v", rows, err)
	}
	fraction := time.Unix(0, 500_000_000).UTC()
	fractionFrame := frame(stamp(30))
	fractionFrame.Contributions[0].Expiration = timestamppb.New(fraction)
	rows, err = snapshotEdgeRows(fractionFrame)
	if err != nil || len(rows) != 2 || !rows[0].expiration.Equal(fraction) {
		t.Fatalf("fractional epoch row = %+v, %v, want %v", rows, err, fraction)
	}
	for _, row := range []int{0, 1} {
		explicitZero := frame(stamp(30))
		explicitZero.Contributions[row].Expiration = timestamppb.New(time.Time{})
		if rows, err := snapshotEdgeRows(explicitZero); err == nil || len(rows) != 0 {
			t.Fatalf("explicit zero-time row %d = %+v, %v, want rejection", row, rows, err)
		}
	}
	for _, tc := range []struct {
		name  string
		frame *pb.SnapshotEdge
	}{
		{"missing Add HLC", frame(nil)},
		{"Add below reset", frame(stamp(10))},
		{"Add equal to reset", frame(stamp(20))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := snapshotEdgeRows(tc.frame); err == nil {
				t.Fatal("invalid mixed Snapshot frame accepted")
			}
		})
	}
	for _, weight := range []struct {
		name  string
		value float32
	}{
		{"NaN", float32(math.NaN())},
		{"positive infinity", float32(math.Inf(1))},
		{"negative infinity", float32(math.Inf(-1))},
	} {
		for _, row := range []struct {
			name  string
			index int
		}{
			{"Put", 0},
			{"Add", 1},
		} {
			t.Run(weight.name+"/"+row.name, func(t *testing.T) {
				invalid := frame(stamp(30))
				invalid.Contributions[row.index].Weight = weight.value
				if rows, err := snapshotEdgeRows(invalid); err == nil || len(rows) != 0 {
					t.Fatalf("invalid source contribution returned rows=%+v, err=%v", rows, err)
				}
			})
		}
	}
	overflow := frame(stamp(30))
	overflow.Hlc = nil
	overflow.Contributions = []*pb.SnapshotEdgeContribution{
		{Weight: math.MaxFloat32, ContribId: append([]byte{1}, make([]byte, 23)...), Hlc: stamp(30)},
		{Weight: math.MaxFloat32, ContribId: append([]byte{2}, make([]byte, 23)...), Hlc: stamp(31)},
	}
	rows, err = snapshotEdgeRows(overflow)
	if err != nil || len(rows) != 2 {
		t.Fatalf("finite overflow sources = %+v, %v", rows, err)
	}
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	for _, row := range rows {
		applySnapshotEdge(cache, overflow.GetTail(), overflow.GetHead(), row.weight,
			row.expiration, row.contribID, row.hlc)
	}
	if got, live := cache.GetWeight("tail", "head"); !live || !math.IsInf(float64(got), 1) {
		t.Fatalf("restored finite contributions yielded %v, live=%t, want +Inf", got, live)
	}

	derived := &pb.SnapshotEdge{
		Tail: "tail", Head: "head",
		DerivedAggregate: &pb.SnapshotEdgeDerivedAggregate{
			Weight: float32(math.Inf(1)),
			Adds:   []*pb.SnapshotEdgeContribution{{Weight: 3, ContribId: id, Hlc: stamp(30)}},
		},
	}
	for _, aggregate := range []float32{float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.NaN())} {
		candidate := proto.Clone(derived).(*pb.SnapshotEdge)
		candidate.DerivedAggregate.Weight = aggregate
		rows, err := snapshotEdgeRows(candidate)
		if err != nil || len(rows) != 2 || !rows[0].derivedAggregate ||
			math.Float32bits(rows[0].weight) != math.Float32bits(aggregate) ||
			rows[1].derivedAggregate || rows[1].contribID.IsZero() || rows[1].hlc.WallNs != 30 {
			t.Fatalf("derived aggregate rows = %+v, %v", rows, err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*pb.SnapshotEdge)
	}{
		{"empty edge", func(e *pb.SnapshotEdge) { e.DerivedAggregate = nil }},
		{"mixed ordinary contributions", func(e *pb.SnapshotEdge) {
			e.Contributions = []*pb.SnapshotEdgeContribution{{Weight: 1}}
		}},
		{"finite forged marker", func(e *pb.SnapshotEdge) { e.DerivedAggregate.Weight = 5 }},
		{"marker with Put floor", func(e *pb.SnapshotEdge) { e.Hlc = stamp(20) }},
		{"invalid marker expiration", func(e *pb.SnapshotEdge) {
			e.DerivedAggregate.Expiration = &timestamppb.Timestamp{Seconds: 253402300800}
		}},
		{"nil nested Add", func(e *pb.SnapshotEdge) { e.DerivedAggregate.Adds[0] = nil }},
		{"nonfinite nested Add", func(e *pb.SnapshotEdge) { e.DerivedAggregate.Adds[0].Weight = float32(math.Inf(-1)) }},
		{"zero nested Add ID", func(e *pb.SnapshotEdge) { e.DerivedAggregate.Adds[0].ContribId = make([]byte, 24) }},
		{"nested Put instead of Add", func(e *pb.SnapshotEdge) { e.DerivedAggregate.Adds[0].ContribId = nil }},
		{"missing nested Add HLC", func(e *pb.SnapshotEdge) { e.DerivedAggregate.Adds[0].Hlc = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := proto.Clone(derived).(*pb.SnapshotEdge)
			tc.change(candidate)
			if rows, err := snapshotEdgeRows(candidate); err == nil || len(rows) != 0 {
				t.Fatalf("malformed derived edge returned rows=%+v, err=%v", rows, err)
			}
		})
	}
}

// TestApplySnapshotEdgeIdempotent is the end-to-end #735 regression against a
// real GraphCache: replaying the SAME zero-cid (LWW/Put-origin) snapshot edge
// many times must NOT accumulate weight. Before the fix, applySnapshotEdge
// routed through AddEdgeWithExpirationContribHLC, whose zero-cid path skips
// dedup and G-Set-appends a fresh contribution on every pass, so the edge
// weight grew without bound on each repeated snapshot / anti-entropy re-sync.
func TestApplySnapshotEdgeIdempotent(t *testing.T) {
	c := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	exp := time.Now().Add(time.Minute)

	t.Run("zero-cid edge does not accumulate across repeated snapshots", func(t *testing.T) {
		var zero graphcache.ContribID
		for i := 0; i < 5; i++ {
			applySnapshotEdge(c, "a", "b", 2.5, exp, zero, hlc.Timestamp{})
		}
		got, ok := c.GetWeight("a", "b")
		if !ok {
			t.Fatalf("edge a->b missing after re-applies")
		}
		if got != 2.5 {
			t.Fatalf("edge weight = %v after 5 zero-cid re-applies; want 2.5 (LWW overwrite, no accumulation)", got)
		}
	})

	t.Run("non-zero-cid edge dedups on ContribID", func(t *testing.T) {
		var cid graphcache.ContribID
		cid[0] = 0x07
		for i := 0; i < 5; i++ {
			applySnapshotEdge(c, "x", "y", 3.0, exp, cid, hlc.Timestamp{})
		}
		got, ok := c.GetWeight("x", "y")
		if !ok {
			t.Fatalf("edge x->y missing after re-applies")
		}
		if got != 3.0 {
			t.Fatalf("edge weight = %v after 5 same-cid re-applies; want 3.0 (G-Set dedup)", got)
		}
	})
}

func TestResumeAfterSnapshot(t *testing.T) {
	t.Run("empty header has no cursor", func(t *testing.T) {
		if got := resumeAfterSnapshot(nil); got.origins != nil || got.local != 0 {
			t.Fatalf("resumeAfterSnapshot(nil) = %+v, want zero cursor", got)
		}
	})

	t.Run("cutoffs advance to the next origin sequence", func(t *testing.T) {
		header := &pb.SnapshotHeader{
			CutoffSeqPerOrigin: map[string]uint64{"origin-a": 7, "origin-b": 12},
			CutoffLocalSeq:     20,
		}
		got := resumeAfterSnapshot(header)
		if got.origins["origin-a"] != 8 || got.origins["origin-b"] != 13 || got.local != 21 {
			t.Fatalf("resume cursor = %+v, want origin-a=8 origin-b=13 local=21", got)
		}
	})

	t.Run("maximum cutoff does not wrap", func(t *testing.T) {
		header := &pb.SnapshotHeader{
			CutoffSeqPerOrigin: map[string]uint64{"origin-max": ^uint64(0)},
			CutoffLocalSeq:     ^uint64(0),
		}
		got := resumeAfterSnapshot(header)
		if got.origins["origin-max"] != ^uint64(0) || got.local != ^uint64(0) {
			t.Fatalf("maximum cutoffs resumed at %+v, want no wrap", got)
		}
	})
}

func TestSnapshotReplayStateFailClosed(t *testing.T) {
	header := &pb.SnapshotHeader{Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	footer := func(v, e, vb, eb uint64, tombstones ...uint64) *pb.SnapshotFooter {
		f := &pb.SnapshotFooter{
			VertexCount: v, EdgeCount: e,
			VertexCausalBarrierCount: vb, EdgeCausalBarrierCount: eb,
		}
		if len(tombstones) >= 2 {
			f.VertexTombstoneCount, f.EdgeTombstoneCount = tombstones[0], tombstones[1]
		}
		if len(tombstones) == 3 {
			f.EdgeContributionTombstoneCount = tombstones[2]
		}
		return f
	}

	t.Run("complete ordered stream", func(t *testing.T) {
		var state snapshotReplayState
		if err := state.acceptHeader(header); err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct {
			kind  string
			phase snapshotFramePhase
		}{
			{"vertex causal barrier", snapshotPhaseVertexBarrier},
			{"edge causal barrier", snapshotPhaseEdgeBarrier},
			{"vertex tombstone", snapshotPhaseVertexTombstone},
			{"edge tombstone", snapshotPhaseEdgeTombstone},
			{"edge contribution tombstone", snapshotPhaseEdgeContributionTombstone},
			{"vertex", snapshotPhaseVertex},
			{"edge", snapshotPhaseEdge},
		} {
			if err := state.acceptBody(step.kind, step.phase); err != nil {
				t.Fatal(err)
			}
		}
		state.counts = snapshotReplayCounts{vertices: 1, edges: 2, vertexBarrier: 3, edgeBarrier: 4, vertexTombstone: 5, edgeTombstone: 6, edgeContributionTombstone: 7}
		if err := state.acceptFooter(footer(1, 2, 3, 4, 5, 6, 7)); err != nil {
			t.Fatal(err)
		}
		if err := state.validateComplete(); err != nil {
			t.Fatal(err)
		}
	})

	for _, tc := range []struct {
		name string
		run  func(*snapshotReplayState) error
	}{
		{"body before header", func(s *snapshotReplayState) error { return s.acceptBody("vertex", snapshotPhaseVertex) }},
		{"missing header", func(s *snapshotReplayState) error { return s.validateComplete() }},
		{"missing footer", func(s *snapshotReplayState) error { _ = s.acceptHeader(header); return s.validateComplete() }},
		{"duplicate header", func(s *snapshotReplayState) error { _ = s.acceptHeader(header); return s.acceptHeader(header) }},
		{"duplicate footer", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			_ = s.acceptFooter(footer(0, 0, 0, 0))
			return s.acceptFooter(footer(0, 0, 0, 0))
		}},
		{"body after footer", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			_ = s.acceptFooter(footer(0, 0, 0, 0))
			return s.acceptBody("edge", snapshotPhaseEdge)
		}},
		{"barrier after live vertex", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			_ = s.acceptBody("vertex", snapshotPhaseVertex)
			return s.acceptBody("edge causal barrier", snapshotPhaseEdgeBarrier)
		}},
		{"tombstone after live vertex", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			_ = s.acceptBody("vertex", snapshotPhaseVertex)
			return s.acceptBody("vertex tombstone", snapshotPhaseVertexTombstone)
		}},
		{"contribution tombstone after live vertex", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			_ = s.acceptBody("vertex", snapshotPhaseVertex)
			return s.acceptBody("edge contribution tombstone", snapshotPhaseEdgeContributionTombstone)
		}},
		{"edge tombstone before vertex tombstone", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			_ = s.acceptBody("edge tombstone", snapshotPhaseEdgeTombstone)
			return s.acceptBody("vertex tombstone", snapshotPhaseVertexTombstone)
		}},
		{"vertex after live edge", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			_ = s.acceptBody("edge", snapshotPhaseEdge)
			return s.acceptBody("vertex", snapshotPhaseVertex)
		}},
		{"footer count mismatch", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			s.counts.vertices = 1
			_ = s.acceptFooter(footer(0, 0, 0, 0))
			return s.validateComplete()
		}},
		{"truncated tombstone count", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			_ = s.acceptBody("vertex tombstone", snapshotPhaseVertexTombstone)
			s.counts.vertexTombstone = 1
			_ = s.acceptFooter(footer(0, 0, 0, 0, 2, 0))
			return s.validateComplete()
		}},
		{"truncated edge contribution tombstone count", func(s *snapshotReplayState) error {
			_ = s.acceptHeader(header)
			_ = s.acceptBody("edge contribution tombstone", snapshotPhaseEdgeContributionTombstone)
			s.counts.edgeContributionTombstone = 1
			_ = s.acceptFooter(footer(0, 0, 0, 0, 0, 0, 2))
			return s.validateComplete()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(&snapshotReplayState{}); err == nil {
				t.Fatal("protocol violation was accepted")
			}
		})
	}
}

func TestSnapshotReplayStateFormatBeforeBody(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header pb.SnapshotFormat
		want   connect.Code
	}{
		{"missing format", pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED, connect.CodeFailedPrecondition},
		{"versioned graph header", pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, connect.Code(0)},
		{"graph receiver rejects receipt header", pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, connect.CodeFailedPrecondition},
		{"unknown header", pb.SnapshotFormat(99), connect.CodeFailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := snapshotReplayState{}
			err := state.acceptHeader(&pb.SnapshotHeader{Format: tc.header})
			if tc.want == 0 {
				if err != nil || !state.gotHeader {
					t.Fatalf("matching header = (%v, got=%v)", err, state.gotHeader)
				}
				return
			}
			if connect.CodeOf(err) != tc.want || state.gotHeader {
				t.Fatalf("mismatched header = (%v, got=%v), want %v and no install", err, state.gotHeader, tc.want)
			}
		})
	}
}

func TestSnapshotTombstoneFields(t *testing.T) {
	stamp := &pb.HLCTimestamp{WallNs: 10, NodeId: append([]byte{1}, make([]byte, 15)...)}
	deadline := time.Now().Add(time.Minute).UTC().Round(0)
	gotTS, gotDeadline, err := snapshotTombstoneFields(stamp, timestamppb.New(deadline))
	if err != nil || gotTS.WallNs != 10 || !gotDeadline.Equal(deadline) {
		t.Fatalf("valid tombstone = (%+v,%v,%v)", gotTS, gotDeadline, err)
	}
	fraction := time.Unix(0, 500_000_000).UTC()
	if _, got, err := snapshotTombstoneFields(stamp, timestamppb.New(fraction)); err != nil || !got.Equal(fraction) {
		t.Fatalf("fraction after epoch = (%v, %v), want %v", got, err, fraction)
	}
	for _, tc := range []struct {
		name       string
		stamp      *pb.HLCTimestamp
		expiration *timestamppb.Timestamp
	}{
		{"missing HLC", nil, timestamppb.New(deadline)},
		{"zero HLC", &pb.HLCTimestamp{NodeId: make([]byte, 16)}, timestamppb.New(deadline)},
		{"short NodeID", &pb.HLCTimestamp{WallNs: 10, NodeId: []byte{1}}, timestamppb.New(deadline)},
		{"zero NodeID", &pb.HLCTimestamp{WallNs: 10, NodeId: make([]byte, 16)}, timestamppb.New(deadline)},
		{"missing expiration", stamp, nil},
		{"invalid expiration", stamp, &timestamppb.Timestamp{Seconds: 253402300800}},
		{"epoch", stamp, timestamppb.New(time.Unix(0, 0).UTC())},
		{"pre-epoch", stamp, timestamppb.New(time.Unix(-1, 0).UTC())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := snapshotTombstoneFields(tc.stamp, tc.expiration); err == nil {
				t.Fatal("malformed tombstone frame accepted")
			}
		})
	}
}

func TestApplySnapshotEdgeEffectPreservesPendingSources(t *testing.T) {
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	cache.RetainDanglingEdgeHistory()
	edge := &pb.SnapshotEdge{Tail: "tail", Head: "head", NoEndpointCreation: true}
	ts := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: hlc.NodeID{1}}
	addTS := ts
	addTS.Logical++
	rows := []snapshotEdgeRow{{weight: 2, hlc: ts}, {weight: 3, contribID: graphcache.ContribID{1}, hlc: addTS}}
	for range 3 {
		for _, row := range rows {
			if err := applySnapshotEdgeEffect(cache, edge, row); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(cache.SnapshotVertices()) != 0 || len(cache.SnapshotEdges()) != 0 {
		t.Fatal("private Snapshot created or exposed endpoints")
	}
	if pending := cache.SnapshotReplication().Graph.Edges; len(pending) != 1 || len(pending[0].Contributions) != 2 {
		t.Fatal("private Snapshot lost/doubled history", pending)
	}
	for _, key := range []string{"tail", "head"} {
		if err := cache.PutVertex(key, &pb.Vertex{Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	if weight, ok := cache.GetWeight("tail", "head"); !ok || weight != 5 {
		t.Fatal("Snapshot replay weight", weight, ok)
	}
	recorder := &recordingApplier{}
	if err := applySnapshotEdgeEffect(recorder, edge, rows[0]); err == nil || len(recorder.putEdges) != 0 {
		t.Fatal("unsupported installer silently downgraded effect", err)
	}
}

func TestPumpSnapshotTailMetadata(t *testing.T) {
	origin := hlc.NodeID{0x64}
	key := hex.EncodeToString(origin[:])
	token := strings.Repeat("ab", 32)
	for _, format := range []pb.SnapshotFormat{pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT} {
		t.Run(format.String(), func(t *testing.T) {
			peer := &installerTestPeer{
				requiredFormat: format, gapFirstSubscribe: true,
				header:             &pb.SnapshotHeader{Format: format, CutoffSeqPerOrigin: map[string]uint64{key: 7}, CutoffLocalSeq: 20},
				snapshotTailValues: []string{token},
			}
			server, transport := startTailMetadataPeer(t, peer)
			installer := &scriptedSnapshotInstaller{required: format}
			receiver := NewPeerSnapshotReceiver(installer)
			next := transport.client.Transport
			var snapshotAdmission *snapshotResponseAdmission
			transport.client.Transport = snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				admission, _ := req.Context().Value(snapshotAdmissionContextKey{}).(*snapshotResponseAdmission)
				switch req.URL.Path {
				case graphv1connect.LanternReplicationServiceSnapshotProcedure:
					snapshotAdmission = admission
				case graphv1connect.LanternReplicationServiceSubscribeProcedure:
					if req.Header.Get(snapshotTailHeader) == token && (admission == nil || admission != snapshotAdmission || receiver.active.Load()) {
						t.Error("live claim must carry the original Snapshot admission after releasing the receive slot")
					}
				}
				return next.RoundTrip(req)
			})
			pump := NewPump(Config{PeerTransport: transport}, nil, receiver)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := pump.session(ctx, server.URL); err != nil {
				t.Fatalf("native tail session: %v", err)
			}
			peer.mu.Lock()
			defer peer.mu.Unlock()
			if len(peer.snapshotTailMetadata) != 1 || len(peer.snapshotTailMetadata[0]) != 1 || peer.snapshotTailMetadata[0][0] != "reserve" {
				t.Fatalf("Snapshot tail request = %v", peer.snapshotTailMetadata)
			}
			if len(peer.subscribeTailMetadata) != 2 || len(peer.subscribeTailMetadata[0]) != 0 || len(peer.subscribeTailMetadata[1]) != 1 || peer.subscribeTailMetadata[1][0] != token {
				t.Fatalf("Subscribe tail metadata = %v", peer.subscribeTailMetadata)
			}
			resume := peer.subscribeRequests[1]
			if resume.GetFromLocalSeq() != 21 || len(resume.GetFromSeqPerOrigin()) != 0 || installer.installCount() != 1 {
				t.Fatalf("reserved tail resume=%v installs=%d", resume, installer.installCount())
			}
		})
	}
}

func TestPumpRetiredPeerCannotFollowStatusOrRestoreTracker(t *testing.T) {
	remote, local := hlc.NodeID{0x72}, hlc.NodeID{0x71}
	peer := &installerTestPeer{selfOrigin: remote, requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	server, transport := startTailMetadataPeer(t, peer)
	var retired atomic.Bool
	source := retireDuringProbeSource{StaticSource{Peers: []string{server.URL}}, &retired}
	state := &tailVectorState{seqs: map[hlc.NodeID]uint64{remote: 1}}
	pump := NewPump(Config{Source: source, PeerTransport: transport, NodeID: local}, state, NewGraphOnlySnapshotInstaller(nil, nil))
	pump.tracker.setState(server.URL, PeerStateStreaming)
	attempt := pump.beginPeerAttempt(server.URL)
	next := transport.client.Transport
	transport.client.Transport = snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(req)
		if req.URL.Path == graphv1connect.LanternReplicationServicePeerStatusProcedure {
			retired.Store(true)
			pump.ForgetPeerObservation(server.URL)
		}
		return resp, err
	})
	if err := pump.sessionAttempt(t.Context(), attempt); !errors.Is(err, errUnapprovedWorkloadPeerOrigin) {
		t.Fatalf("status from a retired interaction = %v", err)
	}
	if subs, snaps := peer.requests(); len(subs) != 0 || len(snaps) != 0 {
		t.Fatalf("retired status opened Subscribe/Snapshot: %d/%d", len(subs), len(snaps))
	}
	if err := pump.applySubscribedMutation(t.Context(), attempt, &pb.Mutation{Origin: remote[:], Seq: 2}, false, false); err != nil {
		t.Fatal(err)
	}
	if seq, tracked := state.LocalSeq(remote), pump.Snapshot(); seq != 2 || len(tracked) != 0 {
		t.Fatalf("late settlement: committed Origin=%d, tracked peers=%v", seq, tracked)
	}
}

func TestPumpSnapshotTailKeepsCertifiedScopedStatus(t *testing.T) {
	own, responder := hlc.NodeID{0x64}, hlc.NodeID{0x65}
	key := hex.EncodeToString(own[:])
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	token := strings.Repeat("ab", 32)
	const remoteSeq = 7
	for _, tc := range []struct {
		name     string
		localSeq uint64
	}{
		{"covered", remoteSeq},
		{"still behind", remoteSeq - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := &installerTestPeer{
				namespaceFormat:   keyspace.Version,
				requiredFormat:    format,
				selfOrigin:        responder,
				gapFirstSubscribe: true,
				extraOrigins: []*pb.OriginState{{
					Origin: own[:], LastSeq: remoteSeq, LastHlc: &pb.HLCTimestamp{NodeId: own[:], WallNs: 1_800_000_000_000_000_000},
				}},
				header: &pb.SnapshotHeader{Format: format, NamespaceFormat: keyspace.Version,
					CutoffSeqPerOrigin: map[string]uint64{key: tc.localSeq}, CutoffLocalSeq: 20},
				snapshotTailValues: []string{token},
			}
			server, transport := startTailMetadataPeer(t, peer)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			baseURL, status, err := transport.peerStatus(ctx, server.URL, nil, keyspace.Version, peerStatusScope{origin: own})
			if err != nil || baseURL != server.URL || !status.hasSelfOrigin || status.selfOrigin != responder ||
				!status.scopedFound || status.scopedSeq != remoteSeq || status.scopedDuplicate || status.originsEmpty {
				t.Fatalf("signed scoped status = %q %+v, %v", baseURL, status, err)
			}
			state := &cursorTestState{fixedLocalState: fixedLocalState{seq: tc.localSeq}, cursor: map[string]uint64{key: tc.localSeq + 1}}
			installer := &scriptedSnapshotInstaller{required: format}
			bootstrap := &bootstrapCount{}
			pump := NewPump(Config{NodeID: own, PeerTransport: transport, NamespaceFormat: keyspace.Version, Lifecycle: bootstrap}, state, installer)
			err = pump.session(ctx, server.URL)
			probes := peer.statusRequests()
			if len(probes) != 2 || !bytes.Equal(probes[1].GetOrigin(), own[:]) {
				t.Fatalf("Pump must use one scoped probe across Snapshot and tail: %v", probes)
			}
			peer.mu.Lock()
			defer peer.mu.Unlock()
			if installer.installCount() != 1 || len(peer.snapshotTailMetadata) != 1 ||
				!slices.Equal(peer.snapshotTailMetadata[0], []string{"reserve"}) {
				t.Fatalf("Snapshot request metadata=%v installs=%d", peer.snapshotTailMetadata, installer.installCount())
			}
			if tc.localSeq < remoteSeq {
				if connect.CodeOf(err) != connect.CodeFailedPrecondition ||
					!strings.Contains(err.Error(), "Snapshot did not cover peer's committed local-origin history") ||
					len(peer.subscribeRequests) != 0 || bootstrap.count != 0 {
					t.Fatalf("uncovered scoped status = %v; Subscribe=%d bootstrap=%d", err, len(peer.subscribeRequests), bootstrap.count)
				}
				return
			}
			if err != nil || len(peer.subscribeRequests) != 2 || len(peer.subscribeTailMetadata[0]) != 0 ||
				!slices.Equal(peer.subscribeTailMetadata[1], []string{token}) || bootstrap.count != 1 {
				t.Fatalf("covered scoped status = %v; Subscribe metadata=%v bootstrap=%d", err, peer.subscribeTailMetadata, bootstrap.count)
			}
			first, tail := peer.subscribeRequests[0], peer.subscribeRequests[1]
			if first.GetFromSeqPerOrigin()[key] != remoteSeq+1 || tail.GetFromLocalSeq() != 21 || len(tail.GetFromSeqPerOrigin()) != 0 {
				t.Fatalf("initial and reserved tail cursors = %v / %v", first, tail)
			}
		})
	}
}

func TestPumpSnapshotTailMissingBeforeInstall(t *testing.T) {
	// An older responder ignores the reservation request and still sends a
	// complete graph image. Exercise the native client configuration over TLS:
	// absence of its new metadata must fail before graph or cursor effects.
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		gapFirstSubscribe: true, frames: graphInstallerLifecycleFrames(),
	}
	server, transport := startTailMetadataPeer(t, peer)
	var events []string
	before := map[string]uint64{"previously-committed": 12}
	stamp := hlc.Timestamp{WallNs: 10, NodeID: hlc.NodeID{0x73}}
	apply := &snapshotLifecycleMutationApplier{events: &events, cutoffs: maps.Clone(before), watermarkHLC: stamp}
	graph := &snapshotLifecycleGraph{events: &events}
	bootstrap := &bootstrapCount{}
	pump := NewPump(Config{PeerTransport: transport, Lifecycle: bootstrap}, apply, testGraphOnlySnapshotInstaller(t, apply, graph))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := pump.session(ctx, server.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("old peer without Snapshot tail support = %v", err)
	}
	if len(events) != 0 || len(apply.finishes) != 0 || !maps.Equal(apply.cutoffs, before) || apply.watermarkHLC != stamp {
		t.Fatalf("unsupported peer caused install or cursor effects: events=%v finishes=%v cutoffs=%v hlc=%v", events, apply.finishes, apply.cutoffs, apply.watermarkHLC)
	}
	if bootstrap.count != 0 {
		t.Fatalf("refused managed Subscribe and Snapshot marked bootstrap %d times", bootstrap.count)
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if len(peer.subscribeRequests) != 1 || len(peer.snapshotRequests) != 1 {
		t.Fatalf("unsupported peer retried without reservation: Subscribe=%d Snapshot=%d", len(peer.subscribeRequests), len(peer.snapshotRequests))
	}
	if len(peer.snapshotTailMetadata) != 1 || len(peer.snapshotTailMetadata[0]) != 1 || peer.snapshotTailMetadata[0][0] != "reserve" {
		t.Fatalf("native Snapshot did not require reservation: %v", peer.snapshotTailMetadata)
	}
	if peer.subscribeRequests[0].GetFromLocalSeq() != 0 || len(peer.subscribeTailMetadata[0]) != 0 {
		t.Fatalf("unsupported peer advanced Subscribe state: request=%v metadata=%v", peer.subscribeRequests[0], peer.subscribeTailMetadata)
	}
}

func TestPumpSnapshotTailKeepsStreamAfterCommittedSelfEcho(t *testing.T) {
	own := hlc.NodeID{0x66}
	state := &coldSelfEchoState{origin: own, allowFilter: true}
	state.seq.Store(1)
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		subscribeMutation: &pb.Mutation{Origin: append([]byte(nil), own[:]...), Seq: 1},
	}
	server := startInstallerTestPeer(t, peer)
	pump := NewPump(Config{NodeID: own, HTTPClient: defaultH2CClient()}, state, NewGraphOnlySnapshotInstaller(state, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := pump.subscribeWithTail(ctx, server.URL, pump.beginPeerAttempt(server.URL), map[string]uint64{hex.EncodeToString(own[:]): 2}, 21, false, strings.Repeat("ab", 32)); err != nil {
		t.Fatalf("owned tail discarded after self echo: %v", err)
	}
	if state.applied.Load() != 0 {
		t.Fatal("committed self echo was applied")
	}
	subscribes, _ := peer.requests()
	if len(subscribes) != 1 {
		t.Fatalf("tail Subscribe count = %d", len(subscribes))
	}
}

type checkedSelfEchoState struct {
	*coldSelfEchoState
	err error
}

func (s *checkedSelfEchoState) CommittedOriginSequence(context.Context, hlc.NodeID) (uint64, error) {
	return 0, s.err
}

func TestPumpSnapshotTailReturnsUnprovedSelfEchoCut(t *testing.T) {
	own := hlc.NodeID{0x66}
	state := &checkedSelfEchoState{
		coldSelfEchoState: &coldSelfEchoState{origin: own, allowFilter: true},
		err:               connect.NewError(connect.CodeDataLoss, errors.New("unproved origin cut")),
	}
	state.seq.Store(1)
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		subscribeMutation: &pb.Mutation{Origin: append([]byte(nil), own[:]...), Seq: 1},
	}
	server := startInstallerTestPeer(t, peer)
	pump := NewPump(Config{NodeID: own, HTTPClient: defaultH2CClient()}, state, NewGraphOnlySnapshotInstaller(state, nil))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := pump.subscribeWithTail(ctx, server.URL, pump.beginPeerAttempt(server.URL), map[string]uint64{hex.EncodeToString(own[:]): 2}, 21, false, strings.Repeat("ab", 32)); !errors.Is(err, state.err) {
		t.Fatalf("Subscribe returned %v, want %v", err, state.err)
	}
	if state.applied.Load() != 0 {
		t.Fatal("self echo with an unproved cut was applied")
	}
}

func TestPumpSnapshotWrapperDoesNotReserveUnusedTail(t *testing.T) {
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	peer := &installerTestPeer{requiredFormat: format}
	server, transport := startTailMetadataPeer(t, peer)
	pump := NewPump(Config{PeerTransport: transport}, nil, &scriptedSnapshotInstaller{required: format})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := pump.snapshot(ctx, server.URL); err != nil {
		t.Fatalf("standalone Snapshot = %v", err)
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if len(peer.snapshotTailMetadata) != 1 || len(peer.snapshotTailMetadata[0]) != 0 {
		t.Fatalf("standalone Snapshot reserved an unused tail: %v", peer.snapshotTailMetadata)
	}
}

func TestPumpSnapshotFailureLogsOneLocalDiagnosticOutcome(t *testing.T) {
	peer := &installerTestPeer{requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		frames: graphInstallerLifecycleFrames(), gapFirstSubscribe: true}
	server := startInstallerTestPeer(t, peer)
	var events []string
	cause := connect.NewError(connect.CodeUnavailable, errors.New("controlled live Begin refusal"))
	apply := &snapshotLifecycleMutationApplier{events: &events, beginErr: cause}
	graph := &snapshotLifecycleGraph{events: &events}
	var logs bytes.Buffer
	pump := NewPump(Config{HTTPClient: defaultH2CClient(),
		Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))}, apply, testGraphOnlySnapshotInstaller(t, apply, graph))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err := pump.session(ctx, server.URL)
	if !errors.Is(err, cause) || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("diagnostic changed local failure: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"transition":"snapshot_finish"`) || !strings.Contains(lines[0], `"snapshot_phase":"live_begin"`) || !strings.Contains(lines[0], `"snapshot_live_started":false`) || !strings.Contains(lines[0], `"snapshot_staged_frames":3`) {
		t.Fatalf("expected one attributed failure outcome: %s", &logs)
	}
}
