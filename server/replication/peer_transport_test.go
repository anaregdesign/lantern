package replication

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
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
	// Exercise status custody independently of the worker's Snapshot client.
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
								_, err = anti.catchUp(ctx, server.URL, server.URL, origin, 1, 1, nil)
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
		mutation, err := readTestMutation(stream)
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
		mutation, err := readTestMutation(stream)
		if mutation != nil || limit > 0 && connect.CodeOf(err) != connect.CodeDataLoss || limit == 0 && err != nil {
			t.Fatalf("legacy identity at limit %d = %v/%v", limit, mutation, err)
		}
		if limit == 0 {
			if _, err := readTestMutation(stream); !errors.Is(err, io.EOF) {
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
		_, err := readTestMutation(stream)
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
