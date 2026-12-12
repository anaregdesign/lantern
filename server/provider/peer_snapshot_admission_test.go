package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

func startPrivateReplicationAdmissionWire(t *testing.T) (*nativeResumeWireFixture, *dataruntime.ServingRuntime) {
	t.Helper()
	peerConfig, _, _ := generatedPeerIdentityFixture(t, 1)
	return startPrivateReplicationAdmissionWireWithConfig(t, peerConfig)
}

func startPrivateReplicationAdmissionWireWithConfig(t *testing.T, peerConfig PeerIdentityConfig) (*nativeResumeWireFixture, *dataruntime.ServingRuntime) {
	t.Helper()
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
	runtime, err := dataruntime.NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 8}, stage, keyspace.Version)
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
	peerServer, cleanup, err := NewPeerPlaneServer(PeerPlaneConfig{ListenAddress: "127.0.0.1:0"}, peer, replication, limits,
		slog.New(slog.NewTextHandler(io.Discard, nil)), certified, nil)
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- peerServer.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		defer cleanup()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	})
	digest := peer.store.Domain().Digest()
	return &nativeResumeWireFixture{
		ctx: ctx, peer: peer, now: peerConfig.Now,
		url: "https://" + peerServer.listener.Addr().String(), domain: hex.EncodeToString(digest[:]),
	}, runtime
}

func TestPrivateSnapshotAdmissionBoundsDecodeAndSharesNativeCredits(t *testing.T) {
	wire, runtime := startPrivateReplicationAdmissionWire(t)
	ctx := wire.ctx
	replication := runtime.Replication()
	for _, major := range []int{1, 2} {
		t.Run(fmt.Sprintf("HTTP%d", major), func(t *testing.T) {
			protocols := new(http.Protocols)
			protocols.SetHTTP1(major == 1)
			protocols.SetHTTP2(major == 2)
			transport := &http.Transport{
				Protocols:             protocols,
				ExpectContinueTimeout: 5 * time.Second,
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS13, RootCAs: wire.peer.roots.Clone(),
					Certificates: []tls.Certificate{wire.peer.certificate}, Time: wire.now,
				},
			}
			client := &http.Client{Transport: transport}
			t.Cleanup(transport.CloseIdleConnections)
			request := func(ctx context.Context, body io.Reader, authenticated bool) *http.Request {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, wire.url+graphv1connect.LanternReplicationServiceSnapshotProcedure, body)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/connect+proto")
				if authenticated {
					req.Header.Set(peerauth.DomainHeader, wire.domain)
				}
				return req
			}
			malformed := func(authenticated bool) *http.Request {
				return request(ctx, bytes.NewReader([]byte{0, 0, 0, 0, 1, 0xff}), authenticated)
			}

			_, first, err := replication.ReserveSnapshotRequest(ctx)
			if err != nil || first == nil {
				t.Fatalf("first native credit: %v", err)
			}
			defer first()
			_, second, err := replication.ReserveSnapshotRequest(ctx)
			if err != nil || second == nil {
				t.Fatalf("second native credit: %v", err)
			}
			defer second()
			if code := privateSnapshotWireError(t, client, malformed(false), major); code != connect.CodeUnavailable.String() {
				t.Fatalf("capacity check preceded peer authorization: %s", code)
			}
			if code := privateSnapshotWireError(t, client, malformed(true), major); code != connect.CodeResourceExhausted.String() {
				t.Fatalf("saturated request reached the decoder: %s", code)
			}
			second()
			// One private credit and two public exports fill the shared workspace.
			// Both Backup calls have returned, but their outer handlers still own
			// terminal writes. The peer must refuse before reading its bad body.
			backupRequest := func(after func()) {
				t.Helper()
				h := ownPublicBackupRequest(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
					if err := runtime.Executor().BackupSnapshot(req.Context(), &pb.BackupSnapshotRequest{}, discardPrivateTestBackup{}); err != nil {
						t.Fatal(err)
					}
					after()
				}), runtime, 0)
				h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodPost, graphv1connect.LanternServiceBackupSnapshotProcedure, nil))
			}
			backupRequest(func() {
				backupRequest(func() {
					if code := privateSnapshotWireError(t, client, malformed(true), major); code != connect.CodeResourceExhausted.String() {
						t.Fatalf("shared capacity did not stop private decode: %s", code)
					}
				})
			})
			if code := privateSnapshotWireError(t, client, malformed(true), major); code != connect.CodeInvalidArgument.String() {
				t.Fatalf("admitted malformed request did not reach the decoder: %s", code)
			}
			// The response may arrive before the outer handler returns the
			// credit. Start the stalled request only after that cleanup.
			waitForPrivateSnapshotCredit(t, ctx, replication)

			reading := make(chan struct{}, 1)
			trace := &httptrace.ClientTrace{Got100Continue: func() { reading <- struct{}{} }}
			stalled := request(httptrace.WithClientTrace(ctx, trace), nil, true)
			stalled.Header.Set("Expect", "100-continue")
			stalled.Header.Set("Connect-Timeout-Ms", "1000")
			stalled.ContentLength = 5
			finished, closeStall := stallPrivateSnapshotRequest(t, transport, stalled, major, reading)
			defer closeStall()
			select {
			case <-reading:
				// net/http sends 100 Continue on the first body read.
			case response := <-finished:
				code := privateSnapshotResponseCode(t, response.result, response.err, major)
				t.Fatalf("stalled request finished before reading with Connect code %q", code)
			case <-ctx.Done():
				t.Fatal("Snapshot did not start reading the admitted body")
			}
			req := &pb.SnapshotRequest{NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
			sink := &privateSnapshotTestSender{}
			if err := replication.Snapshot(ctx, req, sink); connect.CodeOf(err) != connect.CodeResourceExhausted || sink.frames != 0 {
				t.Fatalf("direct Snapshot bypassed the transport's credit: frames=%d, err=%v", sink.frames, err)
			}
			if major == 2 {
				select {
				case response := <-finished:
					if code := privateSnapshotResponseCode(t, response.result, response.err, major); code != connect.CodeDeadlineExceeded.String() {
						t.Fatalf("stalled body completed with %s, want transport deadline", code)
					}
				case <-ctx.Done():
					t.Fatal("the client deadline did not interrupt the server's blocked body read")
				}
			}
			waitForPrivateSnapshotCredit(t, ctx, replication)
			closeStall()
			// The original direct credit is still held. One successful wire
			// Snapshot must use the other credit for both decode and export.
			rpc := graphv1connect.NewLanternReplicationServiceClient(client, wire.url)
			valid := connect.NewRequest(req)
			valid.Header().Set(peerauth.DomainHeader, wire.domain)
			stream, err := rpc.Snapshot(ctx, valid)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			var header, footer bool
			for stream.Receive() {
				header = header || stream.Msg().GetHeader() != nil
				footer = footer || stream.Msg().GetFooter() != nil
			}
			if err := stream.Err(); err != nil || !header || !footer {
				t.Fatalf("recovered wire Snapshot: header=%t footer=%t err=%v", header, footer, err)
			}
		})
	}
}

func TestPrivatePeerStatusAdmissionBoundsDecodeAcrossConnections(t *testing.T) {
	wire, runtime := startPrivateReplicationAdmissionWire(t)
	ctx := wire.ctx
	if _, err := runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "status-origin"}}); err != nil {
		t.Fatal(err)
	}
	newRequest := func(ctx context.Context, body io.Reader) *http.Request {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, wire.url+graphv1connect.LanternReplicationServicePeerStatusProcedure, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/proto")
		req.Header.Set("Connect-Protocol-Version", "1")
		req.Header.Set(peerauth.DomainHeader, wire.domain)
		return req
	}
	stall := func() func() {
		t.Helper()
		reading := make(chan struct{}, 1)
		trace := &httptrace.ClientTrace{Got100Continue: func() { reading <- struct{}{} }}
		requestCtx, cancel := context.WithCancel(ctx)
		req := newRequest(httptrace.WithClientTrace(requestCtx, trace), nil)
		req.Header.Set("Expect", "100-continue")
		req.ContentLength = 1
		transport := wire.httpClient(t, true).Transport.(*http.Transport)
		transport.ExpectContinueTimeout = time.Second
		finished, closeStall := stallPrivateSnapshotRequest(t, transport, req, 2, reading)
		t.Cleanup(func() {
			cancel()
			closeStall()
		})
		select {
		case <-reading:
		case result := <-finished:
			if result.result != nil {
				_ = result.result.Body.Close()
			}
			t.Fatalf("signed PeerStatus finished before reading its body: %v", result.err)
		case <-ctx.Done():
			t.Fatal("PeerStatus did not start reading the admitted body")
		}
		return func() {
			cancel()
			closeStall()
			select {
			case result := <-finished:
				if result.result != nil {
					_ = result.result.Body.Close()
				}
			case <-ctx.Done():
				t.Fatal("canceled PeerStatus request did not return")
			}
		}
	}
	client := wire.httpClient(t, true)
	checkWireError := func(req *http.Request, code connect.Code) {
		t.Helper()
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		var result struct{ Code string }
		if err := json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&result); err != nil {
			t.Fatal(err)
		}
		if response.ProtoMajor != 2 || result.Code != code.String() {
			t.Fatalf("invalid PeerStatus over %s = %s, want %s", response.Proto, result.Code, code)
		}
	}
	func() {
		// The decoder must return even while the oversized upload remains open.
		oversizedCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		body, sender := io.Pipe()
		defer sender.Close()
		go func() {
			_, _ = sender.Write(bytes.Repeat([]byte{'x'}, peerStatusMaxRequestBytes+peerStatusEnvelopeBytes+1))
		}()
		checkWireError(newRequest(oversizedCtx, body), connect.CodeResourceExhausted)
	}()
	first := stall()
	second := stall()
	malformed := func() *http.Request { return newRequest(ctx, bytes.NewReader([]byte{0xff})) }
	unsigned := malformed()
	unsigned.Header.Del(peerauth.DomainHeader)
	checkWireError(unsigned, connect.CodeUnavailable)
	checkWireError(malformed(), connect.CodeResourceExhausted)
	first()
	rpc := graphv1connect.NewLanternReplicationServiceClient(client, wire.url)
	signedStatus := func(req *pb.PeerStatusRequest) *connect.Request[pb.PeerStatusRequest] {
		request := connect.NewRequest(req)
		request.Header().Set(peerauth.DomainHeader, wire.domain)
		return request
	}
	fullRequest := &pb.PeerStatusRequest{NamespaceFormat: keyspace.Version}
	var full *connect.Response[pb.PeerStatusResponse]
	for {
		var err error
		full, err = rpc.PeerStatus(ctx, signedStatus(fullRequest))
		if err == nil {
			break
		}
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatal(err)
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("PeerStatus did not return the canceled request's slot")
		}
	}
	second()
	node := runtime.NodeID()
	if origins := full.Msg.GetOrigins(); len(origins) != 1 || !bytes.Equal(origins[0].GetOrigin(), node[:]) || origins[0].GetLastSeq() != 1 {
		t.Fatalf("full PeerStatus lost the committed Origin: %v", full.Msg)
	}
	grpc := graphv1connect.NewLanternReplicationServiceClient(client, wire.url, connect.WithGRPC())
	point, err := grpc.PeerStatus(ctx, signedStatus(&pb.PeerStatusRequest{
		NamespaceFormat: keyspace.Version, OriginScope: &pb.PeerStatusRequest_ResponderOriginOnly{ResponderOriginOnly: true},
	}))
	if err != nil || len(point.Msg.GetOrigins()) != 1 || !bytes.Equal(point.Msg.GetOrigins()[0].GetOrigin(), node[:]) ||
		point.Msg.GetOrigins()[0].GetLastSeq() != 1 {
		t.Fatalf("point PeerStatus lost the committed Origin: %v, %v", point, err)
	}
	checkWireError(malformed(), connect.CodeInvalidArgument)
}

func TestPrivateSubscribeRefundsIdleSlotsAfterSignedRejoin(t *testing.T) {
	cfg, manifest, key := generatedPeerIdentityFixture(t, 2)
	// Use the loopback workload certificate in OFF, where the signed roster
	// can remove and rejoin this exact member without rebuilding the listener.
	cfg.AuthMode, cfg.CurrentProfile = "off", ""
	cfg.ExpectedDomain, cfg.ExpectedOperatorKey = peerauth.Domain{}, [32]byte{}
	cfg.FixedMembers, cfg.SecurityGeneration = nil, [16]byte{}
	manifest.Domain.AuthMode, manifest.Domain.CurrentProfile = "off", ""
	manifest.Domain.SecurityGeneration, manifest.Domain.WriterPublicKey = [16]byte{}, [32]byte{}
	all := manifest.Members
	withoutSelf := slices.DeleteFunc(slices.Clone(all), func(member peerauth.Member) bool {
		return member.Identity == cfg.SelfIdentity
	})
	write := func(members []peerauth.Member) {
		t.Helper()
		manifest.Members = members
		raw, err := peerauth.SignManifest(manifest, key)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.ManifestFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(all)
	wire, runtime := startPrivateReplicationAdmissionWireWithConfig(t, cfg)
	advance := func(members []peerauth.Member) {
		t.Helper()
		manifest.Version++
		if !slices.Equal(manifest.Members, members) {
			manifest.CohortRevision++
		}
		write(members)
		if err := wire.peer.ReloadMembership(); err != nil {
			t.Fatal(err)
		}
	}
	ctx := wire.ctx
	if _, err := runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "committed"}}); err != nil {
		t.Fatal(err)
	}
	client := graphv1connect.NewLanternReplicationServiceClient(wire.httpClient(t, true), wire.url)
	origin := runtime.NodeID()
	open := func() (*connect.ServerStreamForClient[pb.SubscribeResponse], error) {
		t.Helper()
		request := connect.NewRequest(&pb.SubscribeRequest{NamespaceFormat: keyspace.Version, FromLocalSeq: 1})
		request.Header().Set(peerauth.DomainHeader, wire.domain)
		stream, err := client.Subscribe(ctx, request)
		if err != nil {
			return nil, err
		}
		if !stream.Receive() {
			err = stream.Err()
			_ = stream.Close()
			if err == nil {
				t.Fatal("Subscribe closed without replaying the committed mutation")
			}
			return nil, err
		}
		t.Cleanup(func() { _ = stream.Close() })
		if mutation := stream.Msg().GetMutation(); mutation.GetSeq() != 1 || !bytes.Equal(mutation.GetOrigin(), origin[:]) {
			t.Fatalf("Subscribe replay = %v, want the committed Origin sequence 1", mutation)
		}
		return stream, nil
	}
	fill := func() []*connect.ServerStreamForClient[pb.SubscribeResponse] {
		t.Helper()
		streams := make([]*connect.ServerStreamForClient[pb.SubscribeResponse], 0, peerSubscribeStreamsPerMember)
		for len(streams) < cap(streams) {
			stream, err := open()
			if err == nil {
				streams = append(streams, stream)
				continue
			}
			if connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Fatal(err)
			}
			// The HTTP owner can finish releasing its slot after the
			// client has observed the terminal response.
			select {
			case <-ctx.Done():
				t.Fatalf("only %d ordinary Subscribe slots became available: %v", len(streams), err)
			case <-time.After(5 * time.Millisecond):
			}
		}
		if _, err := open(); connect.CodeOf(err) != connect.CodeResourceExhausted ||
			!strings.Contains(err.Error(), "private Subscribe stream capacity exhausted") {
			t.Fatalf("additional ordinary Subscribe did not hit its member limit: %v", err)
		}
		return streams
	}
	old := fill()
	advance(withoutSelf)
	advance(all)
	for _, stream := range old {
		if stream.Receive() || stream.Err() == nil || ctx.Err() != nil {
			t.Fatalf("old idle Subscribe did not terminate on signed rejoin: %v (client: %v)", stream.Err(), ctx.Err())
		}
	}
	fill()
}

type stalledSnapshotResponse struct {
	result *http.Response
	err    error
}

func stallPrivateSnapshotRequest(t *testing.T, transport *http.Transport, request *http.Request, major int, reading chan<- struct{}) (<-chan stalledSnapshotResponse, func()) {
	t.Helper()
	finished := make(chan stalledSnapshotResponse, 1)
	if major == 2 {
		body, writer := io.Pipe()
		request.Body = body
		go func() {
			resp, err := (&http.Client{Transport: transport}).Do(request)
			finished <- stalledSnapshotResponse{result: resp, err: err}
		}()
		return finished, func() {
			_ = writer.Close()
			_ = body.Close()
		}
	}

	// Keep the HTTP/1.1 connection open and the body unfinished. After 100
	// Continue, observe the runtime's credit without reading a final reply
	// or letting a client-side TLS error close the socket for the server.
	dialer := &tls.Dialer{Config: transport.TLSClientConfig.Clone()}
	conn, err := dialer.DialContext(request.Context(), "tcp", request.URL.Host)
	if err != nil {
		t.Fatal(err)
	}
	if deadline, ok := request.Context().Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	headers := request.Header.Clone()
	headers.Set("Host", request.URL.Host)
	headers.Set("Content-Length", "5")
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\n", request.URL.RequestURI()); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if err := headers.Write(conn); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "\r\n"); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	go func() {
		resp, err := http.ReadResponse(bufio.NewReader(conn), request)
		if err == nil && resp.StatusCode == http.StatusContinue {
			reading <- struct{}{}
			return
		}
		finished <- stalledSnapshotResponse{result: resp, err: err}
	}()
	return finished, func() { _ = conn.Close() }
}

func waitForPrivateSnapshotCredit(t *testing.T, ctx context.Context, replication *dataruntime.Replication) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, release, err := replication.ReserveSnapshotRequest(wait)
		if err == nil && release != nil {
			release()
			return
		}
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("waiting for the stalled request to return its credit: %v", err)
		}
		select {
		case <-ticker.C:
		case <-wait.Done():
			t.Fatal("stalled request retained the credit after its deadline")
		}
	}
}

func privateSnapshotWireError(t *testing.T, client *http.Client, request *http.Request, major int) string {
	t.Helper()
	response, err := client.Do(request)
	return privateSnapshotResponseCode(t, response, err, major)
}

func privateSnapshotResponseCode(t *testing.T, response *http.Response, err error, major int) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.ProtoMajor != major || response.StatusCode != http.StatusOK {
		t.Fatalf("private RPC returned %s over %s", response.Status, response.Proto)
	}
	var envelope [5]byte
	if _, err := io.ReadFull(response.Body, envelope[:]); err != nil || envelope[0] != 2 {
		t.Fatalf("private RPC did not return a Connect end-stream envelope: %x, %v", envelope, err)
	}
	var terminal struct {
		Error struct {
			Code string
		}
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&terminal); err != nil {
		t.Fatal(err)
	}
	return terminal.Error.Code
}

type privateSnapshotTestSender struct{ frames int }

func (s *privateSnapshotTestSender) Send(*pb.SnapshotResponse) error {
	s.frames++
	return nil
}

type discardPrivateTestBackup struct{}

func (discardPrivateTestBackup) Send(*pb.BackupSnapshotResponse) error { return nil }
