package replication

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/proto"
)

func TestVerifiedPeerTransportUsesOwnedClientAndCurrentMembership(t *testing.T) {
	eligible := true
	client := &http.Client{Transport: http.DefaultTransport}
	transport, err := NewVerifiedPeerTransport(client, func(origin string) bool { return eligible && origin == "https://localhost:6391" })
	if err != nil {
		t.Fatal(err)
	}
	if url, err := transport.BaseURL("https://localhost:6391"); err != nil || url != "https://localhost:6391" {
		t.Fatalf("current peer origin = %q, %v", url, err)
	}
	if _, err := transport.BaseURL("https://localhost:6380"); err == nil {
		t.Fatal("unapproved origin eligible")
	}
	eligible = false
	if _, err := transport.BaseURL("https://localhost:6391"); err == nil {
		t.Fatal("removed member still eligible")
	}
	eligible = true
	if _, err := transport.BaseURL("https://localhost:6391"); err != nil {
		t.Fatal("current membership not consulted again", err)
	}
	if transport.client != client {
		t.Fatal("certified client replaced")
	}
}

func TestVerifiedPeerTransportRequiresOwnedClientAndMembership(t *testing.T) {
	client := &http.Client{Transport: http.DefaultTransport}
	for _, tc := range []struct {
		name     string
		client   *http.Client
		approved func(string) bool
	}{
		{"missing client", nil, func(string) bool { return true }},
		{"ambient client", &http.Client{}, func(string) bool { return true }},
		{"missing membership", client, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if transport, err := NewVerifiedPeerTransport(tc.client, tc.approved); err == nil || transport != nil {
				t.Fatal("unowned peer transport accepted")
			}
		})
	}
	for _, transport := range []*PeerTransport{nil, {client: client}} {
		if _, err := transport.BaseURL("https://localhost:6391"); err == nil {
			t.Fatal("missing membership admitted an origin")
		}
	}
}

func TestVerifiedPeerStatusCallersUseOwnedClientAndScope(t *testing.T) {
	own := hlc.NodeID{0x45}
	peer := &installerTestPeer{
		requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		selfOrigin:     hlc.NodeID{0x46},
		originSeq:      1,
	}
	server, transport := startTailMetadataPeer(t, peer)
	workerClient := &http.Client{Transport: snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("signed status used the worker's stream client: %s", req.URL.Path)
		return nil, errors.New("unexpected worker HTTP request")
	})}
	pump := NewPump(Config{NodeID: own, PeerTransport: transport, NamespaceFormat: keyspace.Version}, nil, nil)
	anti := NewAntiEntropy(AntiEntropyConfig{PeerTransport: transport, NamespaceFormat: keyspace.Version}, fixedLocalState{}, nil, nil)
	pump.cfg.HTTPClient, anti.cfg.HTTPClient = workerClient, workerClient
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	// This fixture replies with the standalone namespace. The workflows must
	// reject it after the scoped status probe and before opening another RPC.
	if err := pump.session(ctx, server.URL); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "peer namespace format is incompatible") {
		t.Fatalf("signed Pump accepted incompatible status or bypassed the owned probe: %v", err)
	}
	anti.tickPeer(ctx, server.URL)
	probes := peer.statusRequests()
	want := []*pb.PeerStatusRequest{
		{NamespaceFormat: keyspace.Version, OriginScope: &pb.PeerStatusRequest_Origin{Origin: own[:]}},
		{NamespaceFormat: keyspace.Version, OriginScope: &pb.PeerStatusRequest_ResponderOriginOnly{ResponderOriginOnly: true}},
	}
	if len(probes) != len(want) || !proto.Equal(probes[0], want[0]) || !proto.Equal(probes[1], want[1]) {
		t.Fatalf("signed status requests = %v, want %v", probes, want)
	}
	if subscriptions, snapshots := peer.requests(); len(subscriptions) != 0 || len(snapshots) != 0 {
		t.Fatalf("incompatible status opened Subscribe/Snapshot: %v / %v", subscriptions, snapshots)
	}

	transport.approvedOrigin = func(string) bool { return false }
	if err := pump.session(ctx, server.URL); !errors.Is(err, errUnapprovedWorkloadPeerOrigin) {
		t.Fatalf("retired Pump peer = %v", err)
	}
	anti.tickPeer(ctx, server.URL)
	if probes := peer.statusRequests(); len(probes) != len(want) {
		t.Fatalf("retired peer was still probed: %v", probes)
	}
}

func legacyPeerStatusRows(count int) []*pb.OriginState {
	rows := make([]*pb.OriginState, 0, count)
	for i := range count {
		origin := binary.BigEndian.AppendUint64(make([]byte, 8), uint64(i+1))
		rows = append(rows, &pb.OriginState{Origin: origin, LastSeq: 1, LastHlc: &pb.HLCTimestamp{
			WallNs: 1_800_000_000_000_000_000, NodeId: origin,
		}})
	}
	return rows
}

type peerStatusErrors struct {
	nopAntiEntropyMetrics
	reason string
}

func (m *peerStatusErrors) OnAntiEntropyError(_, reason string) { m.reason = reason }

func TestVerifiedPeerStatusRejectsOversizeBeforeFollowup(t *testing.T) {
	peer := &installerTestPeer{
		namespaceFormat:   keyspace.Version,
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		selfOrigin:        hlc.NodeID{0x46},
		originSeq:         1,
		extraOrigins:      legacyPeerStatusRows(400),
		ignoreStatusScope: true,
	}
	server, transport := startTailMetadataPeer(t, peer)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	installer := &scriptedSnapshotInstaller{required: peer.requiredFormat}
	pump := NewPump(Config{PeerTransport: transport, NamespaceFormat: keyspace.Version, NodeID: hlc.NodeID{0x45}}, nil, installer)
	metrics := &peerStatusErrors{}
	anti := NewAntiEntropy(AntiEntropyConfig{PeerTransport: transport, NamespaceFormat: keyspace.Version, Metrics: metrics}, fixedLocalState{}, nil, installer)
	if err := pump.session(ctx, server.URL); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Errorf("Pump accepted oversized status: %v", err)
	}
	anti.tickPeer(ctx, server.URL)
	if metrics.reason != "peerstatus_failed" {
		t.Errorf("AntiEntropy did not refuse PeerStatus: %q", metrics.reason)
	}
	if subscriptions, snapshots := peer.requests(); len(subscriptions) != 0 || len(snapshots) != 0 {
		t.Errorf("oversized status opened Subscribe/Snapshot: %d/%d", len(subscriptions), len(snapshots))
	}
}

type peerStatusLag struct {
	StaticSource
	cleared bool
}

func (s *peerStatusLag) ObservePeer(string) PeerObservation {
	return func(origin string, gap uint64, record func()) {
		if origin != "" && gap == 0 {
			s.cleared = true
		}
		record()
	}
}

func TestVerifiedPeerStatusRequiresExactPoint(t *testing.T) {
	localID, peerID := hlc.NodeID{0x45}, hlc.NodeID{0x46}
	point := &pb.OriginState{Origin: localID[:], LastSeq: 1}
	invalid := "peer did not return the requested Origin point"
	for _, tc := range []struct {
		name          string
		rows          []*pb.OriginState
		unknownCursor bool
		sameID        bool
		pumpError     string
		absent        bool
	}{
		{name: "unscoped vector", rows: legacyPeerStatusRows(128), pumpError: invalid},
		{name: "point absence", absent: true},
		{name: "unrelated origin", rows: legacyPeerStatusRows(1), pumpError: invalid},
		{name: "duplicate local origin", rows: []*pb.OriginState{point, point}, pumpError: invalid},
		{name: "duplicate local origin with unknown cursor", rows: []*pb.OriginState{point, point}, unknownCursor: true, pumpError: invalid},
		{name: "same NodeID refuses even with unknown cursor", unknownCursor: true, sameID: true, pumpError: "peer and local replica share a NodeID"},
		{name: "zero sequence", rows: []*pb.OriginState{{Origin: localID[:]}}, pumpError: invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := &installerTestPeer{namespaceFormat: keyspace.Version, requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
				selfOrigin: peerID, extraOrigins: tc.rows, ignoreStatusScope: true}
			if tc.sameID {
				peer.selfOrigin = localID
			}
			server, signed := startTailMetadataPeer(t, peer)
			transport, err := NewVerifiedPeerTransportWithMutationLimit(signed.client, signed.approvedOrigin, 32<<10)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			installer := &scriptedSnapshotInstaller{required: peer.requiredFormat}
			state := &cursorTestState{cursor: map[string]uint64{}}
			if tc.unknownCursor {
				state.cursor = nil
			}
			pump := NewPump(Config{PeerTransport: transport, NamespaceFormat: keyspace.Version, NodeID: localID}, state, installer)
			err = pump.session(ctx, server.URL)
			subscriptions, snapshots := peer.requests()
			if tc.pumpError != "" {
				if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), tc.pumpError) ||
					len(subscriptions) != 0 || len(snapshots) != 0 {
					t.Fatalf("Pump status = %v; want %q before Subscribe/Snapshot (%d/%d)", err, tc.pumpError, len(subscriptions), len(snapshots))
				}
			} else if err != nil || len(subscriptions) != 1 || len(snapshots) != 0 {
				t.Fatalf("valid status did not continue with the same responder: %v; Subscribe/Snapshot=%d/%d", err, len(subscriptions), len(snapshots))
			}
			source := &peerStatusLag{}
			anti := NewAntiEntropy(AntiEntropyConfig{PeerTransport: transport, NamespaceFormat: keyspace.Version, NodeID: localID, Source: source}, fixedLocalState{}, nil, installer)
			anti.tickPeer(ctx, server.URL)
			if source.cleared != tc.absent {
				t.Fatalf("AntiEntropy cleared lag = %t, want %t", source.cleared, tc.absent)
			}
			if subs, snaps := peer.requests(); len(subs) != len(subscriptions) || len(snaps) != len(snapshots) {
				t.Fatalf("AntiEntropy opened an unexpected follow-up: Subscribe/Snapshot=%d/%d before, %d/%d after",
					len(subscriptions), len(snapshots), len(subs), len(snaps))
			}
		})
	}
}

func TestPeerStatusProjectionOwnsSelectedValues(t *testing.T) {
	local, responder := hlc.NodeID{0x45}, hlc.NodeID{0x46}
	fingerprint := strings.Repeat("ab", 32)
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	msg := &pb.PeerStatusResponse{
		SelfOrigin: responder[:], NamespaceFormat: keyspace.Version, SearchConfigFingerprint: fingerprint, RequiredSnapshotFormat: format,
		Origins: append(legacyPeerStatusRows(127), &pb.OriginState{
			Origin: local[:], LastSeq: 7, LastHlc: &pb.HLCTimestamp{NodeId: local[:], WallNs: 1_800_000_000_000_000_000},
		}),
		NativeResume: &pb.NativeResumeLimits{MaxFrameBytes: 128, MaxOrigins: 512},
	}
	wire, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var decoded pb.PeerStatusResponse
	if err := proto.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	status := projectPeerStatus(&decoded, peerStatusScope{origin: local})
	clear(wire)
	clear(decoded.GetSelfOrigin())
	rows := decoded.GetOrigins()
	rows[len(rows)-1].Reset()
	clear(rows)
	decoded.GetNativeResume().Reset()
	decoded.Reset()
	want := peerStatusObservation{
		selfOrigin: responder, hasSelfOrigin: true, namespace: keyspace.Version, searchFingerprint: fingerprint, snapshotFormat: format,
		scopedFound: true, scopedSeq: 7, resume: nativeResumeCapability{present: true, maxFrameBytes: 128, maxOrigins: 512},
	}
	if status != want {
		t.Fatalf("projected status after releasing decode inputs = %+v, want %+v", status, want)
	}
}

func TestVerifiedPeerStatusBoundsUnaryBody(t *testing.T) {
	const limit = peerStatusInlineResponseLimit
	for _, tc := range []struct {
		name     string
		size     int
		gzip     bool
		keepOpen bool
		cancel   bool
		want     connect.Code
	}{
		{name: "exact limit reaches decoder", size: limit, want: connect.CodeInvalidArgument},
		{name: "gzip checked before decode", size: limit + 1, gzip: true, want: connect.CodeResourceExhausted},
		{name: "open oversized body is not drained", size: limit + 1, keepOpen: true, want: connect.CodeResourceExhausted},
		{name: "cancellation closes response", size: 1, keepOpen: true, cancel: true, want: connect.CodeCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Repeat([]byte{0x80}, tc.size)
			if tc.gzip {
				var encoded bytes.Buffer
				z := gzip.NewWriter(&encoded)
				if _, err := z.Write(data); err != nil {
					t.Fatal(err)
				}
				if err := z.Close(); err != nil {
					t.Fatal(err)
				}
				data = encoded.Bytes()
			}
			closed := make(chan struct{})
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				defer close(closed)
				w.Header().Set("Content-Type", "application/proto")
				if tc.gzip {
					w.Header().Set("Content-Encoding", "gzip")
				}
				if tc.cancel {
					// Cancellation may let the handler return before the
					// client finishes reading. That must not complete the message.
					w.Header().Set("Content-Length", strconv.Itoa(len(data)+1))
				}
				_, _ = w.Write(data)
				w.(http.Flusher).Flush()
				if tc.keepOpen {
					<-req.Context().Done()
				}
			}))
			t.Cleanup(server.Close)
			client := server.Client()
			reading := make(chan struct{})
			body := peerStatusReadProbe{reading: reading}
			if tc.cancel {
				next := client.Transport
				client.Transport = snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					resp, err := next.RoundTrip(req)
					if err != nil {
						return nil, err
					}
					body.ReadCloser, resp.Body = resp.Body, &body
					return resp, nil
				})
			}
			transport, err := NewVerifiedPeerTransportWithMutationLimit(client, func(addr string) bool { return addr == server.URL }, 2*limit)
			if err != nil {
				t.Fatal(err)
			}
			deadline, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			ctx, cancel := context.WithCancel(deadline)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, _, err := transport.peerStatus(ctx, server.URL, nil, keyspace.Version, peerStatusScope{responderOnly: true})
				result <- err
			}()
			if tc.cancel {
				select {
				case <-reading:
					cancel()
				case <-deadline.Done():
					t.Fatal("PeerStatus did not read the partial response")
				}
			}
			if err := <-result; connect.CodeOf(err) != tc.want {
				t.Fatalf("PeerStatus = %v, want %v", err, tc.want)
			}
			if tc.cancel && !body.closed {
				t.Fatal("PeerStatus did not close the response body")
			}
			select {
			case <-closed:
			case <-deadline.Done():
				t.Fatal("PeerStatus did not release response")
			}
		})
	}
}

type peerStatusReadProbe struct {
	io.ReadCloser
	reading chan struct{}
	partial bool
	closed  bool
}

func (b *peerStatusReadProbe) Read(p []byte) (int, error) {
	if b.partial && b.reading != nil {
		close(b.reading)
		b.reading = nil
	}
	n, err := b.ReadCloser.Read(p)
	b.partial = b.partial || n > 0
	return n, err
}

func (b *peerStatusReadProbe) Close() error {
	err := b.ReadCloser.Close()
	b.closed = true
	return err
}

type mutationLimitPeer struct {
	graphv1connect.UnimplementedLanternReplicationServiceHandler
	frame *pb.SubscribeResponse
}

func (p mutationLimitPeer) PeerStatus(context.Context, *connect.Request[pb.PeerStatusRequest]) (*connect.Response[pb.PeerStatusResponse], error) {
	return connect.NewResponse(&pb.PeerStatusResponse{
		RequiredSnapshotFormat:  pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		SearchConfigFingerprint: strings.Repeat("status", 64),
	}), nil
}

func (p mutationLimitPeer) Subscribe(_ context.Context, req *connect.Request[pb.SubscribeRequest], stream *connect.ServerStream[pb.SubscribeResponse]) error {
	if token, finite := strings.CutPrefix(req.Header().Get(snapshotTailHeader), rpcwire.SnapshotTailFinitePrefix); finite {
		if token == "" {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("missing finite tail token"))
		}
		stream.ResponseHeader().Set(rpcwire.SnapshotTailThroughHeader, "1")
		stream.ResponseTrailer().Set(rpcwire.SnapshotTailCompleteTrailer, "1")
	}
	stream.ResponseHeader().Set(rpcwire.ReplicationStreamAdmissionHeader, rpcwire.ReplicationStreamAccepted)
	return stream.Send(p.frame)
}

type mutationLimitApplier struct{ last *pb.Mutation }

func (a *mutationLimitApplier) LocalSeq(origin hlc.NodeID) uint64 {
	if bytes.Equal(a.last.GetOrigin(), origin[:]) {
		return a.last.GetSeq()
	}
	return 0
}

func (a *mutationLimitApplier) ApplyMutation(_ context.Context, m *pb.Mutation) error {
	a.last = m
	return nil
}

func TestPeerMutationSubscribeUsesCertifiedResponseLimit(t *testing.T) {
	origin := hlc.NodeID{1}
	m := &pb.Mutation{Origin: origin[:], Seq: 1, Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{
		PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "next", Value: &pb.Vertex_String_{String_: strings.Repeat("a", 4096)}}},
	}}}
	frame := &pb.SubscribeResponse{Event: &pb.SubscribeResponse_Mutation{Mutation: m}}
	size := proto.Size(frame)
	for _, encoding := range []struct {
		name        string
		compressMin int
	}{
		{"uncompressed", size + 1},
		{"gzip", 1},
	} {
		t.Run(encoding.name, func(t *testing.T) {
			_, handler := graphv1connect.NewLanternReplicationServiceHandler(mutationLimitPeer{frame: frame},
				connect.WithSendMaxBytes(size), connect.WithCompressMinBytes(encoding.compressMin))
			server := httptest.NewTLSServer(handler)
			t.Cleanup(server.Close)
			for _, limit := range []struct {
				name string
				max  int
				code connect.Code
			}{
				{"matching", size, 0},
				{"smaller receiver", 128, connect.CodeResourceExhausted},
				{"zero", 0, 0},
			} {
				t.Run(limit.name, func(t *testing.T) {
					transport, err := NewVerifiedPeerTransportWithMutationLimit(server.Client(), func(origin string) bool { return origin == server.URL }, limit.max)
					if err != nil {
						t.Fatal(err)
					}
					installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
					for _, route := range []string{"ordinary", "live tail", "anti-entropy", "finite tail", "missing finite token"} {
						t.Run(route, func(t *testing.T) {
							ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
							defer cancel()
							sink := &mutationLimitApplier{}
							pump := NewPump(Config{PeerTransport: transport}, sink, installer)
							anti := NewAntiEntropy(AntiEntropyConfig{PeerTransport: transport, SubscribeTimeout: time.Second}, sink, sink, installer)
							// Even an uncapped verified subscription must use the owned client.
							worker := &http.Client{Transport: snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
								t.Errorf("verified Subscribe used the worker client: %s", req.URL.Path)
								return nil, errors.New("unexpected worker HTTP request")
							})}
							pump.cfg.HTTPClient, anti.cfg.HTTPClient = worker, worker
							var err error
							wantCode := limit.code
							switch route {
							case "ordinary":
								err = pump.session(ctx, server.URL)
							case "live tail":
								err = pump.subscribeWithTail(ctx, server.URL, pump.beginPeerAttempt(server.URL), nil, 1, false, "reservation")
							case "anti-entropy":
								_, err = anti.catchUp(ctx, server.URL, server.URL, origin, 1, 1, nativeResumeCapability{})
							case "finite tail":
								err = anti.catchUpSnapshotTail(ctx, server.URL, 1, "reservation")
							case "missing finite token":
								err = anti.catchUpSnapshotTail(ctx, server.URL, 1, "")
								wantCode = connect.CodeInvalidArgument
							}
							if wantCode == 0 {
								if err != nil || !proto.Equal(sink.last, m) {
									t.Fatalf("receive did not apply the exact mutation: %v", err)
								}
							} else if connect.CodeOf(err) != wantCode || sink.last != nil {
								t.Fatalf("receive applied a mutation or returned the wrong status: %v, want %v", err, wantCode)
							}
						})
					}
				})
			}
		})
	}
}

func TestPeerMutationSubscribeRejectsBeforeProtobufDecode(t *testing.T) {
	// The same malformed wire data reaches the protobuf decoder only when the
	// certified transport limit is absent.
	badProto := bytes.Repeat([]byte{0x80}, 256)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/connect+proto")
		frame := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(badProto)))
		_, _ = w.Write(append(frame, badProto...))
	}))
	t.Cleanup(server.Close)
	for _, test := range []struct {
		limit int
		want  connect.Code
	}{{128, connect.CodeResourceExhausted}, {512, connect.CodeInvalidArgument}, {0, connect.CodeInvalidArgument}} {
		transport, err := NewVerifiedPeerTransportWithMutationLimit(server.Client(), func(string) bool { return true }, test.limit)
		if err != nil {
			t.Fatal(err)
		}
		stream, err := transport.subscribe(t.Context(), server.URL, nil, peerSubscribeRequest{})
		if err != nil {
			t.Fatal(err)
		}
		mutation, err := readTestMutation(t, stream)
		_ = stream.close()
		if mutation != nil || connect.CodeOf(err) != test.want {
			t.Fatalf("receive limit %d got %v / %v, want %v", test.limit, mutation, err, test.want)
		}
		if transport.activeMutationFrames != nil {
			requireActivePeerMutations(t, transport.activeMutationFrames, 0)
		}
	}
}

func TestPeerMutationSubscribeFiniteRejectsLegacyIdentityEnvelope(t *testing.T) {
	frame := &pb.SubscribeResponse{Event: &pb.SubscribeResponse_Checkpoint{
		Checkpoint: &pb.IdentityCheckpoint{LastSeqPerOrigin: map[string]uint64{"legacy": 2}},
	}}
	_, handler := graphv1connect.NewLanternReplicationServiceHandler(mutationLimitPeer{frame: frame})
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	for _, limit := range []int{128, 0} {
		transport, err := NewVerifiedPeerTransportWithMutationLimit(server.Client(), func(string) bool { return true }, limit)
		if err != nil {
			t.Fatal(err)
		}
		stream, err := transport.subscribe(t.Context(), server.URL, nil, peerSubscribeRequest{})
		if err != nil {
			t.Fatal(err)
		}
		mutation, err := readTestMutation(t, stream)
		if mutation != nil || limit > 0 && connect.CodeOf(err) != connect.CodeDataLoss || limit == 0 && err != nil {
			t.Fatalf("legacy identity at limit %d = %v/%v", limit, mutation, err)
		}
		if limit == 0 {
			if _, err := readTestMutation(t, stream); !errors.Is(err, io.EOF) {
				t.Fatalf("uncapped Subscribe did not reach normal completion: %v", err)
			}
		} else {
			requireActivePeerMutations(t, transport.activeMutationFrames, 0)
		}
		_ = stream.close()
	}
}

func TestPeerMutationSubscribeCancellationClosesResponse(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/connect+proto")
		w.(http.Flusher).Flush()
		close(started)
		<-req.Context().Done()
		close(stopped)
	}))
	t.Cleanup(server.Close)
	transport, err := NewVerifiedPeerTransportWithMutationLimit(server.Client(), func(string) bool { return true }, 128)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	stream, err := transport.subscribe(ctx, server.URL, nil, peerSubscribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := readTestMutation(t, stream)
		result <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("peer request had not started")
	}
	requireActivePeerMutations(t, transport.activeMutationFrames, 0)
	cancel()
	if err := <-result; connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("canceled receive = %v", err)
	}
	_ = stream.close()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("canceled receive retained the peer response")
	}
	requireActivePeerMutations(t, transport.activeMutationFrames, 0)
}

func TestVerifiedPeerTransportRejectsInvalidOriginsBeforeMembership(t *testing.T) {
	var checked []string
	transport, err := NewVerifiedPeerTransport(&http.Client{Transport: http.DefaultTransport}, func(origin string) bool {
		checked = append(checked, origin)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{
		"https://peer.example:6391",
		"https://127.0.0.1:6391",
		"https://[::1]:6391",
	} {
		if url, err := transport.BaseURL(origin); err != nil || url != origin {
			t.Fatalf("valid workload origin %q = %q, %v", origin, url, err)
		}
	}
	if len(checked) != 3 {
		t.Fatal("valid origins bypassed membership")
	}
	checked = nil
	for _, origin := range []string{
		"",
		"peer.example:6391",
		"http://peer.example:6391",
		"HTTPS://peer.example:6391",
		"https://user:pass@peer.example:6391",
		"https://peer.example:6391/",
		"https://peer.example:6391/snapshot",
		"https://peer.example:6391/%2f",
		"https://peer.example:6391?query=value",
		"https://peer.example:6391?",
		"https://peer.example:6391#fragment",
		"https:peer.example:6391",
		"https://peer.example",
		"https://peer.example:0",
		"https://peer.example:65536",
		"https://peer.example:06391",
		"https://peer.example:not-a-port",
		"https://:6391",
		"https://[fe80::1%25en0]:6391",
		"https://-peer.example:6391",
		"https://peer-.example:6391",
		"https://peer..example:6391",
		"https://peer_name.example:6391",
		"https://" + strings.Repeat("a", 64) + ".example:6391",
		"https://" + strings.Repeat("peer.", 51) + "example:6391",
	} {
		t.Run(origin, func(t *testing.T) {
			if url, err := transport.BaseURL(origin); err == nil || url != "" {
				t.Fatalf("invalid workload origin eligible: %q", origin)
			}
		})
	}
	if len(checked) != 0 {
		t.Fatal("invalid origins reached membership approval", checked)
	}
}

type admittedMutationTestPeer struct {
	*installerTestPeer
	graphv1connect.UnimplementedLanternNativeResumeServiceHandler
}

func (p *admittedMutationTestPeer) SubscribeWithResume(_ context.Context, stream *connect.BidiStream[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse]) error {
	for {
		_, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	stream.ResponseHeader().Set(rpcwire.ReplicationStreamAdmissionHeader, rpcwire.ReplicationStreamAccepted)
	for _, mutation := range p.subscribeMutations {
		if err := stream.Send(&pb.SubscribeWithResumeResponse{Mutation: mutation}); err != nil {
			return err
		}
	}
	return nil
}

type admittedMutationTestApplier struct {
	tailAppliedState
	directory string
	check     func(context.Context)
}

func (a *admittedMutationTestApplier) ApplyMutation(ctx context.Context, m *pb.Mutation) error {
	a.check(ctx)
	return a.tailAppliedState.ApplyMutation(ctx, m)
}

func (a *admittedMutationTestApplier) CaptureSubscribeResumeFrontier(ctx context.Context, maxBytes uint64) (*snapshotorigin.Spool, error) {
	return snapshotorigin.CaptureGraphOrigins(ctx, a.directory, "mutation-admission-", maxBytes, func(add func(hlc.NodeID, uint64) error, _ func() error) error {
		return add(a.origin, a.seq.Load())
	})
}

func TestPeerMutationResponseAdmissionReachesApply(t *testing.T) {
	for _, route := range []string{"ordinary Pump", "counted Pump", "ordinary anti-entropy", "counted anti-entropy", "finite tail"} {
		t.Run(route, func(t *testing.T) {
			origin := hlc.NodeID{0x41}
			peer := &installerTestPeer{namespaceFormat: keyspace.Version, selfOrigin: origin, originSeq: 3}
			for _, seq := range []uint64{2, 3} {
				peer.subscribeMutations = append(peer.subscribeMutations, &pb.Mutation{
					NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: seq,
					Hlc: &pb.HLCTimestamp{WallNs: int64(seq), NodeId: origin[:]},
					Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
						Vertex: &pb.Vertex{Key: keyspace.DataPrefix + "value"},
					}}},
				})
			}
			var responder graphv1connect.LanternReplicationServiceHandler = peer
			caps := nativeResumeCapability{}
			if strings.HasPrefix(route, "counted") || route == "finite tail" {
				responder = &admittedMutationTestPeer{installerTestPeer: peer}
				caps = nativeResumeCapability{present: true, maxFrameBytes: 128, maxOrigins: 1}
			}
			server, transport := startTailMetadataPeer(t, responder)
			directory, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			parent, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			inherited := new(peerauth.Admission)
			ctx := peerauth.WithResponseAdmission(parent, inherited)
			type markerKey struct{}
			ctx = context.WithValue(ctx, markerKey{}, route)
			wantDeadline, _ := ctx.Deadline()
			var original *peerauth.Admission
			calls := 0
			applier := &admittedMutationTestApplier{
				tailAppliedState: tailAppliedState{origin: origin}, directory: directory,
				check: func(applyCtx context.Context) {
					t.Helper()
					got := peerauth.OriginalResponseAdmission(applyCtx)
					if got == nil || got == inherited || got.Member().Origin != server.URL {
						t.Fatalf("Apply did not receive the TLS response authority: %v", got)
					}
					if deadline, ok := applyCtx.Deadline(); route != "finite tail" && (!ok || deadline != wantDeadline) {
						t.Fatalf("response authority changed the caller deadline: %v", deadline)
					}
					if applyCtx.Value(markerKey{}) != route {
						t.Fatal("Apply lost the caller context")
					}
					if err := got.Check(applyCtx); err != nil {
						t.Fatalf("captured response authority is unavailable: %v", err)
					}
					if original == nil {
						original = got
					} else if original != got {
						t.Fatal("later frame did not retain the exact original response admission")
					}
					calls++
				},
			}
			applier.seq.Store(1)

			switch route {
			case "ordinary Pump":
				pump := NewPump(Config{NamespaceFormat: keyspace.Version, PeerTransport: transport}, applier, nil)
				err = pump.subscribe(ctx, server.URL, pump.beginPeerAttempt(server.URL), nil, 0, false)
			case "counted Pump":
				pump := NewPump(Config{NamespaceFormat: keyspace.Version, PeerTransport: transport}, applier, nil)
				resume, captureErr := transport.resume.capture(ctx, applier, caps)
				if captureErr != nil {
					t.Fatal(captureErr)
				}
				stream, openErr := transport.resume.open(ctx, server.URL, keyspace.Version, false, hlc.NodeID{}, resume)
				if openErr != nil {
					t.Fatal(openErr)
				}
				err = pump.applySubscribedMutations(ctx, pump.beginPeerAttempt(server.URL), stream, false, false)
			case "ordinary anti-entropy", "counted anti-entropy":
				anti := NewAntiEntropy(AntiEntropyConfig{NamespaceFormat: keyspace.Version, PeerTransport: transport, SubscribeTimeout: 2 * time.Second}, applier, applier, nil)
				_, err = anti.catchUp(ctx, server.URL, server.URL, origin, 2, 3, caps)
			case "finite tail":
				anti := NewAntiEntropy(AntiEntropyConfig{NamespaceFormat: keyspace.Version, PeerTransport: transport, SubscribeTimeout: 2 * time.Second}, applier, applier, nil)
				err = anti.catchUpSnapshotTail(ctx, server.URL, 10, "test-tail")
			}
			if err != nil || calls != 2 || applier.seq.Load() != 3 {
				t.Fatalf("Apply calls=%d, sequence=%d, err=%v", calls, applier.seq.Load(), err)
			}
		})
	}
}

func TestUnboundMutationResponseErasesInheritedAdmission(t *testing.T) {
	peer := &installerTestPeer{subscribeMutation: &pb.Mutation{Seq: 1}}
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(peer))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	ctx := peerauth.WithResponseAdmission(t.Context(), new(peerauth.Admission))
	var standalone *PeerTransport
	stream, err := standalone.subscribe(ctx, server.URL, server.Client(), peerSubscribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.close() }()
	called := false
	recvErr, applyErr := stream.receiveMutation(ctx, func(applyCtx context.Context, mutation *pb.Mutation) error {
		called = true
		if mutation.GetSeq() != 1 || peerauth.OriginalResponseAdmission(applyCtx) != nil {
			t.Fatal("unbound response inherited another response's admission")
		}
		return nil
	})
	if !called || recvErr != nil || applyErr != nil {
		t.Fatalf("unbound stream = %t, %v, %v", called, recvErr, applyErr)
	}
}
