package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/proto"
)

func TestPeerResumeUploadBoundsCoverLegacyReceiveBytes(t *testing.T) {
	legacy := &pb.SubscribeRequest{FromSeqPerOrigin: make(map[string]uint64)}
	for i := range 16 {
		origin := hlc.NodeID{byte(i + 1)}
		legacy.FromSeqPerOrigin[hex.EncodeToString(origin[:])] = 1
	}
	receiveBytes := proto.Size(legacy)
	if receiveBytes != len(legacy.GetFromSeqPerOrigin())*legacyResumeMinEntryBytes {
		t.Fatalf("minimum legacy Protobuf map bytes = %d", receiveBytes)
	}
	frame, scratch, ok := peerResumeUploadBounds(receiveBytes, keyspace.Version, false)
	expected, _ := snapshotorigin.GraphStorageBytes(16)
	if !ok || frame != receiveBytes || scratch != expected {
		t.Fatalf("legacy legal request bounds = %d/%d/%t, want %d/%d/true", frame, scratch, ok, receiveBytes, expected)
	}
	frame, scratch, ok = peerResumeUploadBounds(16<<20, keyspace.Version, false)
	if !ok || frame != peerResumeMaxFrame || scratch <= uint64(frame) {
		t.Fatalf("small frames and large admitted frontier = %d/%d/%t", frame, scratch, ok)
	}
}

func TestNativeResumeTLSHTTP2HonorsUploadAdmissionAndHandoff(t *testing.T) {
	first, last := hlc.NodeID{1}, hlc.NodeID{3}
	raw := snapshotorigin.AppendGraphRow(snapshotorigin.AppendGraphRow(nil, first, 5), last, 11)
	frames := nativeResumeTestFrames(raw)
	handoff := make(chan []dataruntime.ResumePosition, 1)
	var calls atomic.Int32
	wire := startNativeResumeWire(t, 1024, func(ctx context.Context, upload *dataruntime.StagedResumeUpload, send func(*pb.Mutation) error) error {
		if calls.Add(1) != 1 {
			return connect.NewError(connect.CodeInternal, errors.New("unexpected second handoff"))
		}
		credit, _ := ctx.Value(peerResumeRequestKey{}).(*peerResumeRequest)
		if credit == nil || credit.scratchFiles != 1 || credit.releaseDecoder != nil {
			return connect.NewError(connect.CodeInternal, errors.New("verified handoff lost its scratch credit"))
		}
		var rows []dataruntime.ResumePosition
		for row, err := range upload.Rows(ctx) {
			if err != nil {
				return err
			}
			rows = append(rows, row)
		}
		handoff <- rows
		next, err := upload.Next(ctx, last)
		if err != nil {
			return err
		}
		return send(&pb.Mutation{Origin: last[:], Seq: next})
	})
	client := wire.connectClient(t)
	firstCtx, stopFirst := context.WithCancel(wire.ctx)
	defer stopFirst()
	firstPending := wire.open(t, client, firstCtx, true)
	second := wire.open(t, client, wire.ctx, true)
	for _, frame := range frames[:2] {
		sendNativeResumeFrame(t, firstPending, frame)
	}
	// Reserve the second upload before its first message. The third peer
	// request is refused with its body still completely unwritten.
	sendNativeResumeFrame(t, second, nil)
	wire.waitSlots(t, 2)
	pressure := wire.open(t, client, wire.ctx, true)
	sendNativeResumeFrame(t, pressure, nil)
	if _, err := pressure.Receive(); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("unread upload under pressure = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("an incomplete upload reached the verified cursor handoff")
	}
	stopFirst()
	if _, err := firstPending.Receive(); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("cancel staged upload = %v", err)
	}
	wire.waitSlots(t, 1)
	if used := len(wire.handler.uploads); used != 1 {
		t.Fatalf("cancel released the wrong request slots: %d", used)
	}

	unknown := proto.Clone(frames[0]).(*pb.SubscribeWithResumeRequest)
	unknown.GetHeader().ProtoReflect().SetUnknown([]byte{0x78, 1})
	bad := wire.open(t, client, wire.ctx, true)
	sendNativeResumeFrame(t, bad, unknown)
	if _, err := bad.Receive(); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("nested unknown Proto field = %v", err)
	}
	wire.waitSlots(t, 1)
	_ = bad.CloseRequest()

	oversized := wire.open(t, client, wire.ctx, true)
	sendNativeResumeFrame(t, oversized, &pb.SubscribeWithResumeRequest{Frame: &pb.SubscribeWithResumeRequest_Chunk{
		Chunk: &pb.ResumeUploadChunk{Rows: make([]byte, 2<<10)},
	}})
	_ = oversized.CloseRequest()
	if _, err := oversized.Receive(); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("per-frame maximum = %v", err)
	}
	wire.waitSlots(t, 1)

	for _, frame := range frames {
		sendNativeResumeFrame(t, second, frame)
	}
	select {
	case <-handoff:
		t.Fatal("sealed upload was handed off before the request half-close")
	case <-time.After(40 * time.Millisecond):
	}
	if err := second.CloseRequest(); err != nil {
		t.Fatal(err)
	}
	reply, err := second.Receive()
	if err != nil || reply.GetMutation().GetSeq() != 12 || !slices.Equal(reply.GetMutation().GetOrigin(), last[:]) {
		t.Fatalf("verified Resume handoff marker = %v, %v", reply, err)
	}
	if _, err := second.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("finished Resume response = %v", err)
	}
	want := []dataruntime.ResumePosition{{Origin: first, Next: 6}, {Origin: last, Next: 12}}
	if got := <-handoff; !slices.Equal(got, want) {
		t.Fatalf("verified cursor = %v, want %v", got, want)
	}
	wire.waitSlots(t, 0)
	if calls.Load() != 1 {
		t.Fatalf("verified uploads handed off %d times", calls.Load())
	}
}

func TestNativeResumeTLSHTTP2HoldsStreamCreditAfterUpload(t *testing.T) {
	first, last := hlc.NodeID{1}, hlc.NodeID{3}
	raw := snapshotorigin.AppendGraphRow(snapshotorigin.AppendGraphRow(nil, first, 5), last, 11)
	frames := nativeResumeTestFrames(raw)
	live := make(chan struct{}, 3)
	firstCanceled, firstReturn := make(chan struct{}), make(chan struct{})
	allowFirstReturn := sync.OnceFunc(func() { close(firstReturn) })
	defer allowFirstReturn()
	var calls atomic.Int32
	wire := startNativeResumeWire(t, 1024, func(ctx context.Context, upload *dataruntime.StagedResumeUpload, send func(*pb.Mutation) error) error {
		isFirst := calls.Add(1) == 1
		if err := upload.Close(); err != nil {
			return err
		}
		if err := send(nil); err != nil {
			return err
		}
		live <- struct{}{}
		<-ctx.Done()
		if isFirst {
			close(firstCanceled)
			<-firstReturn
		}
		return ctx.Err()
	})
	capacity := &wire.handler.capacity
	capacity.mu.Lock()
	maxScratch := capacity.scratchRemaining
	capacity.mu.Unlock()
	waitResources := func(wantStreams int) {
		t.Helper()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			capacity.mu.Lock()
			streams, scratch := capacity.streams, capacity.scratchRemaining
			capacity.mu.Unlock()
			decoders := len(wire.handler.uploads)
			if streams == wantStreams && scratch == maxScratch && decoders == 0 {
				return
			}
			select {
			case <-wire.ctx.Done():
				t.Fatalf("stream count %d, free scratch %d, decoders %d; want %d/%d/0", streams, scratch, decoders, wantStreams, maxScratch)
			case <-ticker.C:
			}
		}
	}
	start := func(client graphv1connect.LanternNativeResumeServiceClient, ctx context.Context) {
		t.Helper()
		stream := wire.open(t, client, ctx, true)
		for _, frame := range frames {
			sendNativeResumeFrame(t, stream, frame)
		}
		if err := stream.CloseRequest(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-live:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	firstClient, secondClient := wire.connectClient(t), wire.connectClient(t)
	firstCtx, stopFirst := context.WithCancel(wire.ctx)
	defer stopFirst()
	start(firstClient, firstCtx)
	start(secondClient, wire.ctx)
	waitResources(2)
	refusedBeforeDecode := func() {
		t.Helper()
		denied := wire.open(t, secondClient, wire.ctx, true)
		// This would be InvalidArgument if it reached the upload decoder.
		sendNativeResumeFrame(t, denied, &pb.SubscribeWithResumeRequest{})
		_ = denied.CloseRequest()
		_, err := denied.Receive()
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("third live stream admission = %v", err)
		}
	}
	refusedBeforeDecode()
	stopFirst()
	select {
	case <-firstCanceled:
	case <-wire.ctx.Done():
		t.Fatal(wire.ctx.Err())
	}
	refusedBeforeDecode()
	allowFirstReturn()
	waitResources(1)
	start(firstClient, wire.ctx)
	waitResources(2)
	if calls.Load() != 3 {
		t.Fatalf("admitted handoffs = %d, want 3", calls.Load())
	}
}

func TestNativeResumeTLSRefusesUnsignedHTTP1AndDisabledLimits(t *testing.T) {
	never := func(context.Context, *dataruntime.StagedResumeUpload, func(*pb.Mutation) error) error {
		t.Error("refused upload reached the verified cursor handoff")
		return nil
	}
	wire := startNativeResumeWire(t, 1024, never)
	unsigned := wire.open(t, wire.connectClient(t), wire.ctx, false)
	sendNativeResumeFrame(t, unsigned, nil)
	if _, err := unsigned.Receive(); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("TLS client without signed membership domain = %v", err)
	}
	wire.waitSlots(t, 0)

	request, err := http.NewRequestWithContext(wire.ctx, http.MethodPost,
		wire.url+graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/connect+proto")
	request.Header.Set("Connect-Protocol-Version", "1")
	request.Header.Set(peerauth.DomainHeader, wire.domain)
	response, err := wire.httpClient(t, false).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.ProtoMajor != 1 || response.StatusCode != http.StatusHTTPVersionNotSupported {
		t.Fatalf("signed HTTP/1.1 request = %s/%d", response.Proto, response.StatusCode)
	}
	wire.waitSlots(t, 0)

	for _, tc := range []struct {
		name    string
		receive int
	}{{name: "unlimited", receive: 0}, {name: "tiny", receive: 40}} {
		t.Run(tc.name, func(t *testing.T) {
			disabled := startNativeResumeWire(t, tc.receive, never)
			if disabled.handler.native != nil || disabled.handler.uploads != nil {
				t.Fatal("constructed an unbounded or too-small native upload owner")
			}
			// A signed H2 request gets refusal without sending any frames.
			stream := disabled.open(t, disabled.connectClient(t), disabled.ctx, true)
			sendNativeResumeFrame(t, stream, nil)
			if _, err := stream.Receive(); connect.CodeOf(err) != connect.CodeUnimplemented {
				t.Fatalf("signed H2 counted Resume with receive max %d = %v", tc.receive, err)
			}
		})
	}
}

func TestNativeResumeTLSHTTP2ShortWireDeadlineInterruptsPendingReceive(t *testing.T) {
	wire := startNativeResumeWire(t, 1024, func(context.Context, *dataruntime.StagedResumeUpload, func(*pb.Mutation) error) error {
		t.Error("unwritten upload reached cursor handoff")
		return nil
	})
	body, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	defer func() { _ = body.Close() }()
	request, err := http.NewRequestWithContext(wire.ctx, http.MethodPost,
		wire.url+graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure, body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/connect+proto")
	request.Header.Set("Connect-Protocol-Version", "1")
	request.Header.Set("Connect-Timeout-Ms", "250")
	request.Header.Set(peerauth.DomainHeader, wire.domain)
	type streamResult struct {
		data []byte
		err  error
	}
	client := wire.httpClient(t, true)
	finished := make(chan streamResult, 1)
	go func() {
		reply, err := client.Do(request)
		if err != nil {
			finished <- streamResult{err: err}
			return
		}
		defer func() { _ = reply.Body.Close() }()
		data, err := io.ReadAll(reply.Body)
		finished <- streamResult{data: data, err: err}
	}()
	wire.waitSlots(t, 1)
	select {
	case result := <-finished:
		if result.err != nil || !bytes.Contains(result.data, []byte("deadline_exceeded")) {
			t.Fatalf("pending body with short wire deadline = %q, %v", result.data, result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("short wire deadline did not interrupt the unread body")
	}
	wire.waitSlots(t, 0)
}

type nativeResumeWireFixture struct {
	ctx     context.Context
	peer    *PeerIdentityRuntime
	now     func() time.Time
	handler *peerResumeUploadHandler
	url     string
	domain  string
}

func startNativeResumeWire(t *testing.T, receiveMax int, consume peerResumeConsumer) *nativeResumeWireFixture {
	t.Helper()
	config, _, _ := generatedPeerIdentityFixture(t, 1)
	return startNativeResumeWireWithConfig(t, config, receiveMax, consume)
}

func startNativeResumeWireWithConfig(t *testing.T, config PeerIdentityConfig, receiveMax int, consume peerResumeConsumer) *nativeResumeWireFixture {
	t.Helper()
	peer, closePeer, err := NewPeerIdentityRuntime(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closePeer)
	handler := newPeerResumeUploadHandler(NetConfig{MaxRecvMsgBytes: receiveMax, MaxSendMsgBytes: 1024}, keyspace.Version, t.TempDir(), false, 1, nil, consume)
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure, handler)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	plane := &PeerPlaneServer{listener: listener, server: &http.Server{TLSConfig: peer.TLSConfig(), Handler: peer.ProtectPeerHTTPHandler(mux)}}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	stopped := make(chan error, 1)
	go func() { stopped <- plane.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	})
	digest := peer.store.Domain().Digest()
	return &nativeResumeWireFixture{
		ctx: ctx, peer: peer, now: config.Now, handler: handler,
		url: "https://" + listener.Addr().String(), domain: hex.EncodeToString(digest[:]),
	}
}

func (f *nativeResumeWireFixture) httpClient(t *testing.T, h2 bool) *http.Client {
	t.Helper()
	protocols := new(http.Protocols)
	protocols.SetHTTP1(!h2)
	protocols.SetHTTP2(h2)
	transport := &http.Transport{
		Protocols: protocols,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, RootCAs: f.peer.roots.Clone(),
			Certificates: []tls.Certificate{f.peer.certificate}, Time: f.now,
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func (f *nativeResumeWireFixture) connectClient(t *testing.T) graphv1connect.LanternNativeResumeServiceClient {
	t.Helper()
	return graphv1connect.NewLanternNativeResumeServiceClient(f.httpClient(t, true), f.url)
}

func (f *nativeResumeWireFixture) open(t *testing.T, client graphv1connect.LanternNativeResumeServiceClient, ctx context.Context, useDomain bool) *connect.BidiStreamForClient[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse] {
	t.Helper()
	stream := client.SubscribeWithResume(ctx)
	if useDomain {
		stream.RequestHeader().Set(peerauth.DomainHeader, f.domain)
	}
	t.Cleanup(func() {
		_ = stream.CloseRequest()
		_ = stream.CloseResponse()
	})
	return stream
}

func (f *nativeResumeWireFixture) waitSlots(t *testing.T, want int) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if len(f.handler.uploads) == want {
			return
		}
		select {
		case <-f.ctx.Done():
			t.Fatalf("native upload slots = %d, want %d: %v", len(f.handler.uploads), want, f.ctx.Err())
		case <-ticker.C:
		}
	}
}

func sendNativeResumeFrame(t *testing.T, stream *connect.BidiStreamForClient[pb.SubscribeWithResumeRequest, pb.SubscribeWithResumeResponse], message *pb.SubscribeWithResumeRequest) {
	t.Helper()
	if err := stream.Send(message); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
}

func nativeResumeTestFrames(raw []byte) []*pb.SubscribeWithResumeRequest {
	digest := sha256.Sum256(raw)
	first := raw[:snapshotorigin.GraphRowBytes]
	rest := raw[snapshotorigin.GraphRowBytes:]
	return []*pb.SubscribeWithResumeRequest{
		{Frame: &pb.SubscribeWithResumeRequest_Header{Header: &pb.ResumeUploadHeader{
			NamespaceFormat: keyspace.Version, AcceptGraphMutations: true,
			OriginCount: uint64(len(raw) / snapshotorigin.GraphRowBytes), OriginSha256: digest[:],
		}}},
		{Frame: &pb.SubscribeWithResumeRequest_Chunk{Chunk: &pb.ResumeUploadChunk{Rows: first}}},
		{Frame: &pb.SubscribeWithResumeRequest_Chunk{Chunk: &pb.ResumeUploadChunk{Start: 1, Rows: rest}}},
		{Frame: &pb.SubscribeWithResumeRequest_Seal{Seal: &pb.ResumeUploadSeal{}}},
	}
}

func TestNativeResumeTLSHTTP2ProductionRouteDeliversProvedHistoryAndLive(t *testing.T) {
	config, _, _ := generatedPeerIdentityFixture(t, 1)
	peer, closePeer, err := NewPeerIdentityRuntime(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closePeer)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	donor, third, self, ahead, otherAhead := hlc.NodeID{1}, hlc.NodeID{3}, hlc.NodeID{5}, hlc.NodeID{7}, hlc.NodeID{8}
	db, err := graphstore.Open(ctx, t.TempDir(), donor)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	stage, err := dataruntime.RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := dataruntime.NewTarpGraphServingRuntime(ctx, graph, db,
		mutationlog.Options{Capacity: 8, SubscriberBuffer: 1}, stage, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	owner, replication := rt.Executor(), rt.Replication()
	apply := func(id hlc.NodeID, seq uint64) {
		t.Helper()
		mutation := &pb.Mutation{
			NamespaceFormat: keyspace.Version,
			Origin:          id[:],
			Seq:             seq,
			Hlc:             &pb.HLCTimestamp{WallNs: time.Now().UnixNano(), NodeId: id[:]},
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: keyspace.DataPrefix + hex.EncodeToString(id[:])},
			}}},
		}
		if err := owner.ApplyMutation(ctx, mutation); err != nil {
			t.Fatalf("apply %x/%d: %v", id, seq, err)
		}
	}
	putDonor := func(key string) {
		t.Helper()
		if _, err := owner.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	putDonor("first")
	apply(third, 1)
	apply(self, 1)
	putDonor("second")

	volume := scratch.NewVolumeBudget(8 << 20)
	if err := db.SetVolumeBudget(volume); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(db.Directory())
	if err != nil {
		t.Fatal(err)
	}
	bytes, _ := snapshotorigin.GraphStorageBytes(2)
	probe, err := volume.Reserve(ctx, dir, bytes, 1)
	closeErr := dir.Close()
	if err := errors.Join(err, closeErr); err != nil {
		probe.Release()
		t.Fatal(err)
	}
	liveCharge := volume.Observe().AccountedBytes
	probe.Release()

	limits := NetConfig{MaxRecvMsgBytes: 1024, MaxSendMsgBytes: 1024}
	certified, err := NewRuntimeCertified(rt, owner, replication, limits)
	if err != nil {
		t.Fatal(err)
	}
	plane, closePlane, err := NewPeerPlaneServer(PeerPlaneConfig{ListenAddress: "127.0.0.1:0"}, peer, replication, limits,
		slog.New(slog.NewTextHandler(io.Discard, nil)), certified, nil)
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- plane.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		defer closePlane()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	})
	digest := peer.store.Domain().Digest()
	wire := &nativeResumeWireFixture{ctx: ctx, peer: peer, now: config.Now,
		url: "https://" + plane.listener.Addr().String(), domain: hex.EncodeToString(digest[:])}
	pc := graphv1connect.NewLanternReplicationServiceClient(wire.httpClient(t, true), wire.url)
	request := connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: keyspace.Version, OriginScope: &pb.PeerStatusRequest_ResponderOriginOnly{ResponderOriginOnly: true}})
	request.Header().Set(peerauth.DomainHeader, wire.domain)
	status, err := pc.PeerStatus(ctx, request)
	if err != nil || status.Msg.GetNativeResume().GetMaxFrameBytes() != 1024 ||
		status.Msg.GetNativeResume().GetMaxOrigins() != 1024/legacyResumeMinEntryBytes {
		t.Fatalf("production counted Resume capability = %v, %v", status, err)
	}

	t.Run("idle mutation stream admission", func(t *testing.T) {
		idleCtx, stopIdle := context.WithTimeout(ctx, 3*time.Second)
		defer stopIdle()
		cursor := map[string]uint64{
			hex.EncodeToString(donor[:]): 3, hex.EncodeToString(third[:]): 2, hex.EncodeToString(self[:]): 2,
		}
		request := connect.NewRequest(&pb.SubscribeRequest{
			NamespaceFormat: keyspace.Version, FromSeqPerOrigin: cursor, AcceptGraphMutations: true,
		})
		request.Header().Set(peerauth.DomainHeader, wire.domain)
		ordinary, err := pc.Subscribe(idleCtx, request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ordinary.Close() }()
		want := []string{rpcwire.ReplicationStreamAccepted}
		if values := ordinary.ResponseHeader().Values(rpcwire.ReplicationStreamAdmissionHeader); !slices.Equal(values, want) {
			t.Fatalf("idle managed Subscribe admission = %v, want %v", values, want)
		}

		frontier := snapshotorigin.AppendGraphRow(nil, donor, 2)
		frontier = snapshotorigin.AppendGraphRow(frontier, third, 1)
		frontier = snapshotorigin.AppendGraphRow(frontier, self, 1)
		counted := wire.open(t, wire.connectClient(t), idleCtx, true)
		defer func() { _ = counted.CloseResponse() }()
		for _, frame := range nativeResumeTestFrames(frontier) {
			sendNativeResumeFrame(t, counted, frame)
		}
		if err := counted.CloseRequest(); err != nil {
			t.Fatal(err)
		}
		if values := counted.ResponseHeader().Values(rpcwire.ReplicationStreamAdmissionHeader); !slices.Equal(values, want) {
			t.Fatalf("idle counted Resume admission = %v, want %v", values, want)
		}
	})

	raw := snapshotorigin.AppendGraphRow(nil, donor, 1)
	raw = snapshotorigin.AppendGraphRow(raw, self, 1)
	raw = snapshotorigin.AppendGraphRow(raw, ahead, 5)
	raw = snapshotorigin.AppendGraphRow(raw, otherAhead, 2)
	frames := nativeResumeTestFrames(raw)
	frames[0].GetHeader().ExcludedGraphOrigin = self[:]
	client := wire.connectClient(t)
	streamCtx, stop := context.WithCancel(ctx)
	defer stop()
	stream := wire.open(t, client, streamCtx, true)
	for _, frame := range frames {
		sendNativeResumeFrame(t, stream, frame)
	}
	if err := stream.CloseRequest(); err != nil {
		t.Fatal(err)
	}
	readMutation := func(id hlc.NodeID, seq uint64) {
		t.Helper()
		reply, err := stream.Receive()
		if err != nil || !slices.Equal(reply.GetMutation().GetOrigin(), id[:]) || reply.GetMutation().GetSeq() != seq {
			t.Fatalf("native counted mutation = %v, %v; want %x/%d", reply, err, id, seq)
		}
	}
	readMutation(third, 1)
	readMutation(donor, 2)
	apply(self, 2) // GraphOnly exclusion also applies after the upload is closed.
	for i := uint64(1); i <= 6; i++ {
		apply(ahead, i)
	}
	readMutation(ahead, 6)
	for i := uint64(1); i <= 3; i++ {
		apply(otherAhead, i)
	}
	readMutation(otherAhead, 3)
	if got := volume.Observe().AccountedBytes; got != liveCharge {
		t.Fatalf("production live Resume volume charge = %d, want %d", got, liveCharge)
	}
	stop()
	_, _ = stream.Receive()

	// The same exact cursor lacks third-origin history once its original
	// operation has genuinely been evicted from the certified donor cut.
	for i := range 9 {
		putDonor(fmt.Sprintf("advance-%d", i))
	}
	gapped := wire.open(t, client, ctx, true)
	for _, frame := range frames {
		sendNativeResumeFrame(t, gapped, frame)
	}
	_ = gapped.CloseRequest()
	reply, err := gapped.Receive()
	transient, classificationErr := replicationstatus.IsTransientGap(err)
	if reply != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition || transient || classificationErr != nil {
		t.Fatalf("true retained history gap = %v, %v (transient %t/%v)", reply, err, transient, classificationErr)
	}
	if value := gapped.ResponseHeader().Get(rpcwire.ReplicationStreamAdmissionHeader); value != "" {
		t.Fatalf("refused counted Resume advertised admission %q", value)
	}
}

func TestPeerResumeStreamAndScratchCreditsReleaseIndependently(t *testing.T) {
	pool := peerStreamCapacity{
		streamsPerMember: make(map[[16]byte]int), maxStreams: 4, maxPerMember: 2, scratchRemaining: 100,
	}
	a, b, c := [16]byte{1}, [16]byte{2}, [16]byte{3}
	first, second := pool.reserveStream(a), pool.reserveStream(a)
	third, fourth := pool.reserveStream(b), pool.reserveStream(c)
	request := &peerResumeRequest{capacity: &pool}
	firstScratch, secondScratch := request.reserveScratch(20), request.reserveScratch(80)
	if first == nil || second == nil || third == nil || fourth == nil ||
		firstScratch == nil || secondScratch == nil || request.reserveScratch(0) != nil ||
		pool.reserveScratch(1) != nil || pool.reserveStream(c) != nil {
		t.Fatal("credits did not enforce stream count and scratch bytes")
	}
	firstScratch()
	retryScratch := pool.reserveScratch(20)
	if retryScratch == nil || pool.reserveStream(a) != nil {
		t.Fatal("refunded disk credit also returned a live stream slot")
	}
	fourth()
	if pool.reserveStream(a) != nil {
		t.Fatal("a free cohort slot bypassed the member limit")
	}
	second()
	replacement := pool.reserveStream(a)
	if replacement == nil || pool.reserveScratch(1) != nil {
		t.Fatal("refunded stream credit did not stay independent of scratch capacity")
	}
	for _, release := range []func(){first, third, replacement, secondScratch, retryScratch} {
		release()
	}
	if pool.streams != 0 || len(pool.streamsPerMember) != 0 || pool.scratchRemaining != 100 {
		t.Fatalf("credits remain charged: streams=%d free scratch=%d", pool.streams, pool.scratchRemaining)
	}
}

func TestNativeResumeTLSHTTP2RetiresAfterSignedRejoin(t *testing.T) {
	config, manifest, key := generatedPeerIdentityFixture(t, 2)
	// OFF permits changing the signed roster while the private listener
	// remains in place. The loopback TLS client exercises local removal.
	config.AuthMode, config.CurrentProfile = "off", ""
	config.ExpectedDomain = peerauth.Domain{}
	config.ExpectedOperatorKey = [32]byte{}
	config.FixedMembers = nil
	config.SecurityGeneration = [16]byte{}
	manifest.Domain.AuthMode, manifest.Domain.CurrentProfile = "off", ""
	manifest.Domain.SecurityGeneration = [16]byte{}
	manifest.Domain.WriterPublicKey = [32]byte{}

	all := manifest.Members
	others := make([]peerauth.Member, 0, len(all)-1)
	for _, member := range all {
		if member.Identity != config.SelfIdentity {
			others = append(others, member)
		}
	}
	if len(others) != 1 {
		t.Fatal("fixture has no alternate signed member")
	}
	write := func(members []peerauth.Member) {
		t.Helper()
		manifest.Members = members
		raw, err := peerauth.SignManifest(manifest, key)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config.ManifestFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(all)

	limits := NetConfig{MaxRecvMsgBytes: 1024, MaxSendMsgBytes: 1024}
	donor := openCountedPumpTestNode(t, t.TempDir(), hlc.NodeID{9}, false, true, limits)
	entered, stopped := make(chan *peerauth.Admission, 2), make(chan error, 2)
	wire := startNativeResumeWireWithConfig(t, config, limits.MaxRecvMsgBytes, func(ctx context.Context, upload *dataruntime.StagedResumeUpload, send func(*pb.Mutation) error) error {
		admission, ok := peerauth.AdmissionFromContext(ctx)
		if !ok {
			return peerauth.ErrMembership
		}
		err := donor.data.Replication().SubscribeCounted(ctx, upload, func(m *pb.Mutation) error {
			if m != nil {
				return errors.New("empty donor sent a mutation")
			}
			if err := send(nil); err != nil {
				return err
			}
			entered <- admission
			return nil
		})
		stopped <- err
		return err
	})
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
	raw := snapshotorigin.AppendGraphRow(snapshotorigin.AppendGraphRow(nil, hlc.NodeID{1}, 5), hlc.NodeID{2}, 8)
	excluded := hlc.NodeID{3}
	raw = snapshotorigin.AppendGraphRow(raw, excluded, 1)
	frames := nativeResumeTestFrames(raw)
	frames[0].GetHeader().ExcludedGraphOrigin = excluded[:]
	sparseBytes, _ := snapshotorigin.GraphStorageBytes(2)
	capacity := &wire.handler.capacity
	capacity.mu.Lock()
	maxScratch := capacity.scratchRemaining
	capacity.mu.Unlock()
	waitCapacity := func(wantStreams int, wantScratch uint64) {
		t.Helper()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			capacity.mu.Lock()
			streams, scratch := capacity.streams, capacity.scratchRemaining
			memberCount := len(capacity.streamsPerMember)
			capacity.mu.Unlock()
			if streams == wantStreams && memberCount == wantStreams && scratch == wantScratch {
				return
			}
			select {
			case <-wire.ctx.Done():
				t.Fatalf("live handler capacity = %d/%d/%d, want %d/%d/%d", streams, memberCount, scratch, wantStreams, wantStreams, wantScratch)
			case <-ticker.C:
			}
		}
	}
	client := wire.connectClient(t)
	start := func() *peerauth.Admission {
		t.Helper()
		stream := wire.open(t, client, wire.ctx, true)
		for _, frame := range frames {
			sendNativeResumeFrame(t, stream, frame)
		}
		if err := stream.CloseRequest(); err != nil {
			t.Fatal(err)
		}
		select {
		case admission := <-entered:
			waitCapacity(1, maxScratch-sparseBytes)
			return admission
		case err := <-stopped:
			t.Fatalf("Resume ended before the live handoff: %v", err)
		case <-wire.ctx.Done():
			t.Fatal("Resume did not reach the live owner", wire.ctx.Err())
		}
		return nil
	}

	old := start()
	advance(all)
	if old.Check(wire.ctx) != nil {
		t.Fatal("unchanged signed renewal revoked the original Resume")
	}
	advance(others)
	advance(all)
	if !errors.Is(old.Check(wire.ctx), peerauth.ErrMembership) {
		t.Fatal("exact signed rejoin reauthorized an old live Resume")
	}
	select {
	case err := <-stopped:
		if err == nil {
			t.Fatal("retired Resume did not report authority loss")
		}
	case <-wire.ctx.Done():
		t.Fatal("retired Resume did not relinquish its live handler")
	}

	waitCapacity(0, maxScratch)
	fresh := start()
	if fresh.Member() != old.Member() || fresh.SamePeer(old) || fresh.Check(wire.ctx) != nil {
		t.Fatal("fresh Resume failed to own the rejoined membership")
	}
}
