package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
)

func startPeerPlaneRequest(t *testing.T, handler http.Handler, configure ...func(*PeerPlaneServer)) (context.CancelFunc, <-chan error, <-chan struct{}) {
	t.Helper()
	seed := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	tlsConfig, client := seed.TLS.Clone(), seed.Client()
	seed.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{TLSConfig: tlsConfig, Handler: handler}
	t.Cleanup(func() { _ = server.Close() })
	p := &PeerPlaneServer{server: server, listener: listener}
	for _, apply := range configure {
		apply(p)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		response, _ := client.Get("https://" + listener.Addr().String())
		if response != nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
	}()
	t.Cleanup(client.CloseIdleConnections)
	return cancel, done, requestDone
}

func TestPeerPlaneRunCancelsCooperativeStreamAndJoins(t *testing.T) {
	for _, holdAfterCancellation := range []bool{false, true} {
		name := "idle_subscription"
		if holdAfterCancellation {
			name = "entered_work_must_join"
		}
		t.Run(name, func(t *testing.T) {
			entered := make(chan int, 1)
			canceled, joined, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			released := false
			defer func() {
				if !released {
					close(release)
				}
			}()
			cancel, done, requestDone := startPeerPlaneRequest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(joined)
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				entered <- r.ProtoMajor
				<-r.Context().Done()
				close(canceled)
				if holdAfterCancellation {
					<-release
				}
			}))
			select {
			case major := <-entered:
				if major != 1 {
					t.Fatal("stream did not use the private client's HTTP/1.1 protocol", major)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("private stream did not enter")
			}
			// The client remains alive. Only the post-drain Run owner is canceled.
			cancel()
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("Run cancellation did not reach the active request")
			}
			if holdAfterCancellation {
				select {
				case err := <-done:
					t.Fatal("Run returned before entered work joined", err)
				case <-time.After(50 * time.Millisecond):
				}
			}
			close(release)
			released = true
			select {
			case err := <-done:
				if err != nil {
					t.Fatal("cooperative private stop failed", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("private worker did not join before its shutdown deadline")
			}
			select {
			case <-joined:
			default:
				t.Fatal("Run returned without joining the request handler")
			}
			select {
			case <-requestDone:
			case <-time.After(time.Second):
				t.Fatal("stream client did not observe completion")
			}
		})
	}
}

func TestPeerPlaneRunReturnsDrainTimeout(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	cancel, done, requestDone := startPeerPlaneRequest(t, http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		close(entered)
		// Deliberately ignore request cancellation: a real failure must retain
		// the shutdown deadline and forced-close error after cooperative repair.
		<-release
	}))
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("private TLS request did not enter")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("private forced close became orderly success", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("private worker did not join")
	}
	<-requestDone
}

func TestPeerPlaneDisabledStillRequiresCertifiedServiceAndJoins(t *testing.T) {
	data := securityDataFixture(t)
	svc := data.Executor()
	rep := data.Replication()
	if _, _, err := NewPeerPlaneServer(PeerPlaneConfig{}, nil, rep, NetConfig{}, nil, runtimeCertified{}, nil); err == nil {
		t.Fatal("private surface ignored runtime identity")
	}
	cert, err := NewRuntimeCertified(data, svc, rep, NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	server, cleanup, err := NewPeerPlaneServer(PeerPlaneConfig{}, nil, rep, NetConfig{}, slog.New(slog.NewTextHandler(io.Discard, nil)), cert, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("disabled private lifecycle did not join")
	}
}

func TestPeerListenerAdoptionRequiresExactRuntime(t *testing.T) {
	data := securityDataFixture(t)
	svc := data.Executor()
	rep := data.Replication()
	cert, err := NewRuntimeCertified(data, svc, rep, NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"foreign_replication", "frame", "missing_workload", "unexpected_private"} {
		t.Run(phase, func(t *testing.T) {
			owner, err := listenerlaunch.Reserve(t.Context(), true)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			_, address := owner.Addresses()
			config := PeerPlaneConfig{ListenAddress: address}
			certified := cert
			switch phase {
			case "foreign_replication":
				certified.replication = nil
			case "frame":
				certified.replicationSendMaxBytes = 1
			case "unexpected_private":
				config.ListenAddress = ""
			}
			if _, cleanup, err := NewPeerPlaneServer(config, nil, rep, NetConfig{}, nil, certified, owner); err == nil {
				cleanup()
				t.Fatal("private guard bypassed")
			}
			// A failing guard cannot consume the role-bound capability.
			if listener, err := owner.Peer(address); err != nil {
				t.Fatal("failed guard consumed private listener", err)
			} else {
				_ = listener.Close()
			}
		})
	}
}

func TestPeerPlaneRunClosesAndJoinsSnapshotTailsBeforeHTTPShutdown(t *testing.T) {
	entered, tailClosing, releaseTail := make(chan struct{}), make(chan struct{}), make(chan struct{})
	httpShutdown := make(chan struct{})
	defer func() {
		select {
		case <-releaseTail:
		default:
			close(releaseTail)
		}
	}()
	cancel, done, requestDone := startPeerPlaneRequest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(entered)
		<-r.Context().Done()
	}), func(p *PeerPlaneServer) {
		p.closeSnapshotTails = func() {
			close(tailClosing)
			<-releaseTail
		}
		p.server.RegisterOnShutdown(func() { close(httpShutdown) })
	})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("private request did not enter")
	}
	cancel()
	select {
	case <-tailClosing:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not close detached Snapshot tails")
	}
	select {
	case <-httpShutdown:
		t.Fatal("HTTP shutdown ran before Snapshot tail owners joined")
	case err := <-done:
		t.Fatal("Run returned before Snapshot tail owners joined", err)
	default:
	}
	close(releaseTail)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("private worker did not join after tail close completed")
	}
	select {
	case <-httpShutdown:
	case <-time.After(time.Second):
		t.Fatal("HTTP shutdown did not follow Snapshot tail close")
	}
	<-requestDone
}

func TestPeerPlaneDisabledClosesSnapshotTails(t *testing.T) {
	closed := false
	server := &PeerPlaneServer{closeSnapshotTails: func() { closed = true }}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := server.Run(ctx); err != nil || !closed {
		t.Fatalf("disabled private lifecycle did not close tails: closed=%v, err=%v", closed, err)
	}
}

func TestPrivateSubscribeSharesHistoricalReplayCreditAndRefundsOnCancel(t *testing.T) {
	const relayCapacity = 3
	peerConfig, _, _ := generatedPeerIdentityFixture(t, 1)
	peer, closePeer, err := NewPeerIdentityRuntime(peerConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closePeer)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	stage, err := dataruntime.RestoreGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dataruntime.NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: relayCapacity}, stage, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	replication := runtime.Replication()
	limits := NetConfig{MaxRecvMsgBytes: 1 << 20, MaxSendMsgBytes: 1 << 20}
	certified, err := NewRuntimeCertified(runtime, runtime.Executor(), replication, limits)
	if err != nil {
		t.Fatal(err)
	}

	// Keep the first response larger than the HTTP/2 receive window even
	// with compression. The two unread responses then hold their replay pins.
	payload := make([]byte, 256<<10)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	for i, key := range []string{"first", "second", "third"} {
		value := []byte(key)
		if i == 0 {
			value = payload
		}
		if _, err := runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: value}},
		}); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}
	planeConfig := PeerPlaneConfig{ListenAddress: "127.0.0.1:0"}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, invalidSize := range []int{0, 1} {
		invalid := limits
		invalid.MaxRecvMsgBytes = invalidSize
		if server, cleanup, err := NewPeerPlaneServer(planeConfig, peer, replication, invalid, logger, certified, nil); err == nil {
			cleanup()
			t.Fatalf("signed peer listener accepted unusable Resume limit %d: %v", invalidSize, server)
		}
	}
	server, cleanup, err := NewPeerPlaneServer(planeConfig, peer, replication, limits, logger, certified, nil)
	if err != nil {
		t.Fatal(err)
	}
	const completionHeader = "Lantern-Test-Track-Completion"
	firstFinished := make(chan struct{})
	handler := server.server.Handler
	server.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(completionHeader) == "1" {
			defer close(firstFinished)
		}
		handler.ServeHTTP(w, r)
	})
	stopped := make(chan error, 1)
	go func() { stopped <- server.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		defer cleanup()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	})

	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	transport := &http.Transport{
		Protocols: protocols,
		HTTP2:     &http.HTTP2Config{MaxReceiveBufferPerStream: 16 << 10},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, RootCAs: peer.roots.Clone(),
			Certificates: []tls.Certificate{peer.certificate}, Time: peerConfig.Now,
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := graphv1connect.NewLanternReplicationServiceClient(&http.Client{Transport: transport}, "https://"+server.listener.Addr().String())
	digest := peer.store.Domain().Digest()
	domain := hex.EncodeToString(digest[:])
	newSubscribeRequest := func(from uint64, projection pb.SubscribeProjection, authenticate bool) *connect.Request[pb.SubscribeRequest] {
		req := connect.NewRequest(&pb.SubscribeRequest{FromLocalSeq: from, NamespaceFormat: keyspace.Version, Projection: projection})
		if authenticate {
			req.Header().Set(peerauth.DomainHeader, domain)
		}
		return req
	}
	const full = pb.SubscribeProjection_SUBSCRIBE_PROJECTION_FULL_MUTATION
	const identity = pb.SubscribeProjection_SUBSCRIBE_PROJECTION_IDENTITY_ONLY
	fullRequest := func(from uint64) *connect.Request[pb.SubscribeRequest] {
		return newSubscribeRequest(from, full, true)
	}
	open := func(req *connect.Request[pb.SubscribeRequest]) (*connect.ServerStreamForClient[pb.SubscribeResponse], context.CancelFunc) {
		t.Helper()
		child, stop := context.WithCancel(ctx)
		t.Cleanup(stop)
		stream, err := client.Subscribe(child, req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stream.Close() })
		return stream, stop
	}
	waitPins := func(want uint64) {
		t.Helper()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			got := db.StorageObservation().GraphReadViews
			if got == want {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("native replay pins = %d, want %d: %v", got, want, ctx.Err())
			case <-ticker.C:
			}
		}
	}
	assertRefused := func(from uint64, projection pb.SubscribeProjection, authenticate bool, want connect.Code) {
		t.Helper()
		stream, err := client.Subscribe(ctx, newSubscribeRequest(from, projection, authenticate))
		if err == nil {
			defer func() { _ = stream.Close() }()
			if stream.Receive() {
				t.Fatal("refused Subscribe sent a frame")
			}
			err = stream.Err()
		}
		if got := connect.CodeOf(err); got != want {
			t.Fatalf("Subscribe refusal = %v (%v), want %v", err, got, want)
		}
	}

	firstRequest := fullRequest(1)
	firstRequest.Header().Set(completionHeader, "1")
	first, cancelFirst := open(firstRequest)
	second, cancelSecond := open(fullRequest(1))
	waitPins(2)
	assertRefused(1, full, false, connect.CodeUnavailable)
	assertRefused(1, full, true, connect.CodeResourceExhausted)
	assertRefused(0, identity, true, connect.CodeResourceExhausted)
	waitPins(2)

	live, cancelLive := open(fullRequest(relayCapacity + 1))
	if header := live.ResponseHeader(); header.Get("Content-Type") == "" {
		t.Fatal("live-only Subscribe did not complete its handshake")
	}
	cancelLive()
	_ = live.Close()
	waitPins(2)

	cancelFirst()
	_ = first.Close()
	// The pin drops before the reference credit is refunded. Handler return
	// joins the subscription cleanup before the retry uses that credit.
	select {
	case <-firstFinished:
	case <-ctx.Done():
		t.Fatalf("canceled historical Subscribe did not finish: %v", ctx.Err())
	}
	waitPins(1)
	retry, cancelRetry := open(fullRequest(1))
	if !retry.Receive() {
		t.Fatalf("historical retry did not resume: %v", retry.Err())
	}
	entries := retry.Msg().GetMutation().GetOp().GetReplicatedPutVertices().GetEntries()
	if len(entries) != 1 || !bytes.Equal(entries[0].GetLive().GetBytes(), payload) {
		t.Fatal("historical retry did not replay the original first value")
	}
	cancelSecond()
	_ = second.Close()
	cancelRetry()
	_ = retry.Close()
	waitPins(0)

	oversized := connect.NewRequest(&pb.SubscribeRequest{NamespaceFormat: strings.Repeat("x", peerSubscribeMaxRequestBytes+1)})
	oversized.Header().Set(peerauth.DomainHeader, domain)
	rejected, err := client.Subscribe(ctx, oversized)
	if err == nil {
		defer func() { _ = rejected.Close() }()
		if rejected.Receive() {
			t.Fatal("oversized Subscribe received a frame")
		}
		err = rejected.Err()
	}
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("ordinary Subscribe did not enforce its smaller request limit: %v", err)
	}

	stopLive := make([]context.CancelFunc, peerSubscribeStreamsPerMember)
	for i := range stopLive {
		stream, stop := open(fullRequest(relayCapacity + 1))
		stopLive[i] = stop
		if header := stream.ResponseHeader(); header.Get("Content-Type") == "" {
			t.Fatal("live stream did not complete its handshake")
		}
	}
	assertRefused(relayCapacity+1, full, true, connect.CodeResourceExhausted)
	stopLive[0]()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		stream, stop := open(fullRequest(1))
		if stream.Receive() {
			stop()
			break
		}
		stop()
		if connect.CodeOf(stream.Err()) != connect.CodeResourceExhausted {
			t.Fatalf("ordinary Subscribe did not recover after stream cancellation: %v", stream.Err())
		}
		select {
		case <-ctx.Done():
			t.Fatal("ordinary Subscribe cancellation did not refund the stream slot")
		case <-ticker.C:
		}
	}
	for _, stop := range stopLive[1:] {
		stop()
	}
}

func TestPrivateSubscribeResumesLargeOriginFrontier(t *testing.T) {
	const capacity, buffer = 386, 4
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	config, _, _ := generatedPeerIdentityFixture(t, 1)
	peer, closePeer, err := NewPeerIdentityRuntime(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closePeer)
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	rt, err := dataruntime.OpenGraphDatabase(ctx, t.TempDir(), hlc.NodeID{1}, graph,
		mutationlog.Options{Capacity: capacity, SubscriberBuffer: buffer}, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	owner, replica := rt.Executor(), rt.Replication()
	limits := NetConfig{MaxRecvMsgBytes: 1 << 20, MaxSendMsgBytes: 1 << 20}
	certified, err := NewRuntimeCertified(rt, owner, replica, limits)
	if err != nil {
		t.Fatal(err)
	}
	plane, cleanup, err := NewPeerPlaneServer(PeerPlaneConfig{ListenAddress: "127.0.0.1:0"}, peer, replica, limits,
		slog.New(slog.NewTextHandler(io.Discard, nil)), certified, nil)
	if err != nil {
		t.Fatal(err)
	}
	returned := make(chan struct{}, 1)
	handler := plane.server.Handler
	plane.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { returned <- struct{}{} }()
		if req.ProtoMajor != 2 || req.TLS == nil || len(req.TLS.VerifiedChains) == 0 {
			t.Error("expected signed binary Connect over mutual TLS and HTTP/2")
		}
		handler.ServeHTTP(w, req)
	})
	stopped := make(chan error, 1)
	go func() { stopped <- plane.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		defer cleanup()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	})
	digest := peer.store.Domain().Digest()
	wire := &nativeResumeWireFixture{peer: peer, now: config.Now, url: "https://" + plane.listener.Addr().String(), domain: hex.EncodeToString(digest[:])}
	client := graphv1connect.NewLanternReplicationServiceClient(wire.httpClient(t, true), wire.url)

	var committed []*pb.Mutation
	origin := func(index int) hlc.NodeID {
		// Donor Origin order is different from retained local order.
		n := capacity - index
		return hlc.NodeID{2, byte(n >> 8), byte(n)}
	}
	key := func(index int, seq uint64) string { return fmt.Sprintf("resume/%d/%d", index, seq) }
	apply := func(index int, seq uint64) {
		t.Helper()
		id, now := origin(index), time.Now()
		m := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: id[:], Seq: seq,
			Hlc: &pb.HLCTimestamp{WallNs: now.UnixNano(), NodeId: id[:]},
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: keyspace.DataPrefix + key(index, seq), Value: &pb.Vertex_Uint64{Uint64: seq},
				Expiration: timestamppb.New(now.Add(time.Hour)),
			}}}},
		}
		if err := owner.ApplyMutation(ctx, m); err != nil {
			t.Fatalf("commit Origin %d seq %d: %v", index, seq, err)
		}
		committed = append(committed, m)
	}
	check := func(rows map[string]uint64, want []*pb.Mutation, wantGap bool) {
		t.Helper()
		for _, projection := range []pb.SubscribeProjection{
			pb.SubscribeProjection_SUBSCRIBE_PROJECTION_FULL_MUTATION,
			pb.SubscribeProjection_SUBSCRIBE_PROJECTION_IDENTITY_ONLY,
		} {
			req := connect.NewRequest(&pb.SubscribeRequest{
				NamespaceFormat: keyspace.Version, Projection: projection, FromSeqPerOrigin: rows,
			})
			if width := proto.Size(req.Msg); width >= peerSubscribeMaxRequestBytes {
				t.Fatalf("fixture vector width %d does not fit the ordinary server input limit", width)
			}
			req.Header().Set(peerauth.DomainHeader, wire.domain)
			call, stop := context.WithCancel(ctx)
			defer stop()
			stream, err := client.Subscribe(call, req)
			status := "ok"
			if err == nil {
				defer func() { _ = stream.Close() }()
				if wantGap {
					if stream.Receive() {
						t.Fatalf("%v history gap emitted a frame", projection)
					}
					err = stream.Err()
				}
			}
			if wantGap {
				transient, detailErr := replicationstatus.IsTransientGap(err)
				if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "gapped: origin") ||
					transient || detailErr != nil {
					t.Fatalf("%v history gap = %v, want FailedPrecondition", projection, err)
				}
				status = connect.CodeFailedPrecondition.String()
			} else {
				if err != nil {
					t.Fatal(err)
				}
				for i, expected := range want {
					if !stream.Receive() {
						t.Fatalf("%v stopped at retained frame %d: %v", projection, i, stream.Err())
					}
					frame := stream.Msg()
					if projection == pb.SubscribeProjection_SUBSCRIBE_PROJECTION_FULL_MUTATION {
						if !proto.Equal(frame.GetMutation(), expected) {
							t.Fatalf("full retained frame %d = %v, want %v", i, frame, expected)
						}
						continue
					}
					chunk := frame.GetIdentityChunk()
					keys := chunk.GetVertexKeys()
					if !bytes.Equal(chunk.GetOrigin(), expected.GetOrigin()) || chunk.GetSeq() != expected.GetSeq() ||
						!proto.Equal(chunk.GetHlc(), expected.GetHlc()) || chunk.GetOperation() != pb.IdentityOperation_IDENTITY_OPERATION_PUT_VERTEX ||
						!chunk.GetIsLast() || chunk.GetChunkIndex() != 0 || chunk.GetFirstItemIndex() != 0 ||
						len(keys) != 1 || keys[0] != expected.GetOp().GetPutVertex().GetVertex().GetKey() {
						t.Fatalf("identity retained frame %d = %v, want %x/%d", i, frame, expected.GetOrigin(), expected.GetSeq())
					}
				}
			}
			stop()
			select {
			case <-returned:
			case <-ctx.Done():
				t.Fatal("subscription did not return after cancellation", ctx.Err())
			}
			if pins := rt.GraphStore().StorageObservation().GraphReadViews; pins != 0 {
				t.Fatalf("%v retained %d Graph pins after returning", projection, pins)
			}
			t.Logf("SUBSCRIBE projection=%v cursor_rows=%d request_bytes=%d replayed=%d status=%s",
				projection, len(rows), proto.Size(req.Msg), len(want), status)
		}
	}

	first, other := origin(0), origin(1)
	cursor := map[string]uint64{hex.EncodeToString(first[:]): 2, strings.Repeat("f", 32): 7}
	apply(0, 1)
	apply(1, 1)
	apply(0, 2)
	i := 2
	for _, size := range []int{16, 129, 384} {
		for ; i < size; i++ {
			apply(i, 1)
		}
		count, capLog, evicted := rt.MutationLogStats()
		if count != size+1 || capLog != capacity || evicted != 0 {
			t.Fatalf("unexpected retained window at %d Origins: %d/%d, evicted %d", size, count, capLog, evicted)
		}
		t.Logf("FRONTIER selected=%d retained=%d relay_capacity=%d cursor_rows=%d concurrency=1", size, count, capLog, len(cursor))
		check(cursor, committed[1:], false)
	}
	// An explicit vector above the sender's inline policy still fits the
	// server's existing protobuf input limit, including omitted Origins.
	for i := 1; i < 129; i++ {
		id := origin(i)
		cursor[hex.EncodeToString(id[:])] = 1
	}
	check(cursor, committed[1:], false)

	// Evict one covered row and then the first needed row. The latter's
	// Origin remains selected even though its only retained row is gone.
	for seq := uint64(3); seq <= 5; seq++ {
		apply(0, seq)
	}
	if count, capLog, evicted := rt.MutationLogStats(); count != capacity || capLog != capacity || evicted != 2 {
		t.Fatalf("wrong gap fixture: %d/%d retained, %d evicted", count, capLog, evicted)
	}
	type selected struct {
		witness           dataruntime.TarpBackupWitness
		revision, lineage uint64
	}
	selection := func() selected {
		t.Helper()
		db := rt.GraphStore()
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = view.Close() }()
		witness, err := rt.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil || witness.LocalSeq != uint64(len(committed)) {
			t.Fatalf("selected Relay witness = %+v, %v", witness, err)
		}
		if seq, err := owner.CommittedOriginSequence(ctx, other); err != nil || seq != 1 {
			t.Fatalf("expired Relay row changed selected Origin: %d/%v", seq, err)
		}
		vertex, err := owner.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key(1, 1)})
		want := proto.CloneOf(committed[1].GetOp().GetPutVertex().GetVertex())
		want.Key = key(1, 1)
		if err != nil || !proto.Equal(vertex.GetVertex(), want) {
			t.Fatalf("retired Relay row changed selected Graph value or TTL: %v/%v", vertex, err)
		}
		return selected{witness: witness, revision: view.Revision, lineage: view.Lineage()}
	}
	selectedBefore := selection()
	delete(cursor, hex.EncodeToString(other[:])) // An omitted position needs seq 1.
	check(cursor, nil, true)
	cursor[hex.EncodeToString(other[:])] = 2
	check(cursor, committed[2:], false)
	if selection() != selectedBefore {
		t.Fatal("refusal or retry changed the selected Graph/Origin/Relay cut")
	}
	t.Log("CUT gap and retry kept the selected Graph/Origin/Relay witness unchanged")
}
