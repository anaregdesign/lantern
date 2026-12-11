package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func TestTarpRetainedRelayPinsExactPayloadsAcrossEvictionAndReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	r, s := openTarpTestRuntime(t, dir, 2)
	payload := bytes.Repeat([]byte{0x8f}, 128<<10)
	for _, key := range []string{"a", "b"} {
		if _, err := s.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: payload}}}); err != nil {
			t.Fatal(err)
		}
	}
	checkRefs := func() {
		t.Helper()
		for _, e := range r.log.RetainedEntries() {
			if ref, ok := e.Op.(relayOrigin); !ok || ref.Digest == ([32]byte{}) {
				t.Fatalf("ring retained %T instead of a durable reference", e.Op)
			}
		}
	}
	checkRefs()
	before := assertPublishedRelayStorageBytes(t, r)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, s = openTarpTestRuntime(t, dir, 2)
	checkRefs()
	if got := assertPublishedRelayStorageBytes(t, r); got != before || got < 2*uint64(len(payload)) {
		t.Fatalf("reopened relay charge = %d, want %d including both values", got, before)
	}
	refBytes := uint64(unsafe.Sizeof(relayOrigin{}))
	budget, err := mutationlog.NewReplayBudget(2*(uint64(unsafe.Sizeof(mutationlog.Entry{}))+refBytes), refBytes)
	if err != nil {
		t.Fatal(err)
	}
	st, err := r.log.SubscribeStreamWithTickets(1, nil, budget, r.tarp.peerLiveQueues.Reserve)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := r.log.SubscribeStreamWithTickets(2, nil, budget, r.tarp.peerLiveQueues.Reserve); !errors.Is(err, mutationlog.ErrReplayBudgetExceeded) {
		t.Fatalf("second replay under pressure = %v", err)
	}
	if views := r.GraphStore().StorageObservation().GraphReadViews; views != 1 {
		t.Fatalf("refused replay left %d Graph views, want the original view only", views)
	}
	// No subscriber payload has been consumed. Evict the entire original
	// physical suffix and retain its two records through the pin only.
	for _, k := range []string{"c", "d", "e"} {
		if _, err := s.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: k}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := assertPublishedRelayStorageBytes(t, r); got == 0 || got >= before {
		t.Fatalf("current suffix = %d bytes while old %d-byte suffix is pinned", got, before)
	}
	for i, key := range []string{"a", "b"} {
		select {
		case ticket := <-st.Entries():
			if _, ok := graphMutationFromLog(ticket.Op); ok || ticket.Seq != uint64(i+1) {
				t.Fatalf("historical queue returned a payload or wrong position: %T/%d", ticket.Op, ticket.Seq)
			}
			e, deliver, err := st.ResolveDelivery(t.Context(), ticket)
			if err != nil || !deliver {
				t.Fatalf("resolve %s from the original cut = %t, %v", key, deliver, err)
			}
			m, ok := graphMutationFromLog(e.Op)
			if !ok {
				t.Fatalf("missing replay %s: %v", key, st.Err())
			}
			rows := m.GetOp().GetReplicatedPutVertices().GetEntries()
			if len(rows) != 1 || e.Seq != uint64(i+1) || rows[0].GetLive().GetKey() != key || !bytes.Equal(rows[0].GetLive().GetBytes(), payload) {
				t.Fatalf("wrong pinned payload at seq %d: %T", e.Seq, m.GetOp().GetOp())
			}
			if i == 1 && r.GraphStore().StorageObservation().GraphReadViews != 0 {
				t.Fatal("the final historical payload still pins its Graph cut")
			}
		case <-time.After(time.Second):
			t.Fatal("blocked replay")
		}
	}
	<-st.Done()
	if st.Err() != mutationlog.ErrGapped {
		t.Fatalf("wanted actual post-window gap, got %v", st.Err())
	}
	canceled, err := r.log.SubscribeStreamWithTickets(4, nil, budget, r.tarp.peerLiveQueues.Reserve)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = canceled.Close() })
	var abandoned mutationlog.Entry
	select {
	case abandoned = <-canceled.Entries():
	case <-time.After(time.Second):
		t.Fatal("blocked waiting for historical ticket")
	}
	if views := r.GraphStore().StorageObservation().GraphReadViews; views != 1 {
		t.Fatalf("blocked first historical delivery owns %d Graph views, want 1", views)
	}
	if err := canceled.Close(); err != nil {
		t.Fatal(err)
	}
	if views := r.GraphStore().StorageObservation().GraphReadViews; views != 0 {
		t.Fatalf("canceled historical delivery retained %d Graph views", views)
	}
	if _, _, err := canceled.ResolveDelivery(t.Context(), abandoned); !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned historical ticket opened a read: %v", err)
	}
}

func TestTarpRetainedRelayReadErrorFencesServing(t *testing.T) {
	for _, mode := range []string{"detached", "startup"} {
		t.Run(mode, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			var r *ServingRuntime
			var s *Executor
			if mode == "startup" {
				r, s = openNamespacedStoredPrefixRuntime(t, dir)
			} else {
				r, s = openTarpTestRuntime(t, dir, 3)
			}
			pub := s.Public()
			if _, err := pub.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "original"}}); err != nil {
				t.Fatal(err)
			}
			err := r.GraphStore().Update(func(gen uint64, snap *tarp.Snapshot, b *tarp.WriteBatch) error {
				key := tarpEntryKey(gen, 1)
				raw, err := snap.Get(key)
				if err != nil {
					return err
				}
				raw = bytes.Clone(raw)
				raw[len(raw)-1] ^= 1
				b.Put(key, raw)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "startup" {
				rep := r.Replication()
				err = r.CertifyStartupInstallation(s, rep, 0)
				if r.frames != nil || s.frames != nil || rep.frames != nil {
					t.Fatal("corruption installed a startup frame proof")
				}
			} else {
				err = r.log.VisitRetained(func(mutationlog.Entry) error { t.Fatal("corrupt entry delivered"); return nil })
			}
			if !errors.Is(err, errInvalidRetainedRelay) || r.GraphStore().StorageObservation().GraphReadViews != 0 {
				t.Fatalf("corruption not refused with pin released: %v", err)
			}
			if _, err = pub.GetVertex(t.Context(), &pb.GetVertexRequest{Key: "original"}); err == nil {
				t.Fatal("corrupt history left public reads open")
			}
		})
	}
}

func TestNativeOrdinaryTicketsResolveExactGraphAndReceipt(t *testing.T) {
	for _, receipt := range []bool{false, true} {
		name := "Graph"
		if receipt {
			name = "Receipt"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var runtime *ServingRuntime
			var executor *Executor
			if receipt {
				cfg := durableRuntimeTestConfig("")
				cfg.NamespaceFormat = keyspace.Version
				runtime, executor = openTarpReceiptTestRuntime(t, dir, cfg, true)
			} else {
				runtime, executor = openNamespacedStoredPrefixRuntime(t, dir)
			}
			ctx, _ := newSnapshotTailAdmissionFixture(t, 1).context(t, 0, 5*time.Second)
			sub, err := runtime.Replication().subscribeOrdinary(ctx, 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sub.Close() }()
			value := bytes.Repeat([]byte{0x8f}, 128<<10)
			req := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "native", Value: &pb.Vertex_Bytes{Bytes: value}}}}
			if receipt {
				req.ReceiptContext = publicReceiptContext(t, runtime, 0x42, 1)
			}
			if _, err := executor.Public().PutVertices(ctx, req); err != nil {
				t.Fatal(err)
			}
			if got := assertPublishedRelayStorageBytes(t, runtime); got < uint64(len(value)) {
				t.Fatalf("native durable row was undercharged: %d bytes for %d payload bytes", got, len(value))
			}
			var ticket mutationlog.Entry
			select {
			case ticket = <-sub.Entries():
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if _, ok := graphMutationFromLog(ticket.Op); ok || ticket.Seq != 1 {
				t.Fatalf("ordinary native live queue delivered a full payload or wrong position: %T/%d", ticket.Op, ticket.Seq)
			}
			resolved, deliver, err := sub.ResolveDelivery(ctx, ticket)
			if err != nil || !deliver {
				t.Fatalf("delivery = %t, %v", deliver, err)
			}
			m, ok := graphMutationFromLog(resolved.Op)
			node := runtime.clock.NodeID()
			if !ok || resolved.Seq != ticket.Seq || resolved.HLC != ticket.HLC ||
				m.GetSeq() != 1 || !bytes.Equal(m.GetOrigin(), node[:]) || m.GetNamespaceFormat() != keyspace.Version {
				t.Fatalf("ticket did not resolve the committed Origin/envelope: %+v/%v", resolved, ok)
			}
			if receipt {
				items := m.GetOp().GetReplicatedReceiptVertexPut().GetItems()
				if len(items) != 1 || !bytes.Equal(items[0].GetOriginal().GetBytes(), value) ||
					!bytes.Equal(items[0].GetAccepted().GetLive().GetBytes(), value) ||
					!bytes.Equal(items[0].GetReceipt().GetOperationId(), req.ReceiptContext.OperationIds[0]) {
					t.Fatal("ticket resolution changed original, accepted or Receipt evidence")
				}
			} else {
				items := m.GetOp().GetReplicatedPutVertices().GetEntries()
				if len(items) != 1 || !bytes.Equal(items[0].GetLive().GetBytes(), value) {
					t.Fatal("ticket resolution changed graph payload")
				}
			}
			if views := runtime.GraphStore().StorageObservation().GraphReadViews; views != 0 {
				t.Fatalf("resolved payload retained %d storage pins", views)
			}
			stop := errors.New("historical payload delivered")
			err = runtime.Replication().Subscribe(ctx, &pb.SubscribeRequest{
				FromLocalSeq: 1, NamespaceFormat: keyspace.Version, AcceptGraphMutations: true, AcceptReceiptEnvelopes: receipt,
			}, subscribeTestSender(func(frame *pb.SubscribeResponse) error {
				if !proto.Equal(frame.GetMutation(), m) || runtime.GraphStore().StorageObservation().GraphReadViews != 0 {
					t.Fatal("historical full Subscribe changed the live mutation or retained its read pin")
				}
				if receipt && runtime.tarp.relayDeliveryBudget.fallback.TryAcquire(1) {
					runtime.tarp.relayDeliveryBudget.fallback.Release(1)
					t.Fatal("Receipt history released its workspace before Send returned")
				}
				return stop
			}))
			if !errors.Is(err, stop) {
				t.Fatalf("historical full Subscribe did not deliver: %v", err)
			}
			if receipt {
				if !runtime.tarp.relayDeliveryBudget.fallback.TryAcquire(1) {
					t.Fatal("failed Receipt Send did not release its workspace")
				}
				runtime.tarp.relayDeliveryBudget.fallback.Release(1)
			}
		})
	}
}

type nativeLiveTicketHeldSender struct {
	snapshotTailClaimSender
	release <-chan struct{}
}

func (s *nativeLiveTicketHeldSender) Send(frame *pb.SubscribeResponse) error {
	if err := s.snapshotTailClaimSender.Send(frame); err != nil {
		return err
	}
	select {
	case <-s.release:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func TestNativeOrdinarySubscribeEvictedLiveTicketRequestsReconnect(t *testing.T) {
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 2)
	ctx, cancel := newSnapshotTailAdmissionFixture(t, 1).context(t, 0, 5*time.Second)
	defer cancel()
	goAhead := make(chan struct{})
	sender := &nativeLiveTicketHeldSender{
		snapshotTailClaimSender: snapshotTailClaimSender{
			ctx: ctx, ready: make(chan struct{}), frames: make(chan *pb.SubscribeResponse),
		},
		release: goAhead,
	}
	done := make(chan error, 1)
	go func() {
		done <- runtime.Replication().Subscribe(ctx, &pb.SubscribeRequest{FromLocalSeq: 1}, sender)
	}()
	select {
	case <-sender.ready:
	case err := <-done:
		t.Fatalf("ordinary Subscribe refused: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	put := func(key string) {
		t.Helper()
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	put("one")
	select {
	case frame := <-sender.frames:
		if frame.GetMutation().GetSeq() != 1 {
			t.Fatalf("first live frame = %v", frame)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if views := runtime.GraphStore().StorageObservation().GraphReadViews; views != 0 {
		t.Fatalf("blocked Send retained %d storage pins", views)
	}
	put("two")
	put("three")
	put("four")
	close(goAhead)
	select {
	case err := <-done:
		if transient, detailErr := replicationstatus.IsTransientGap(err); detailErr != nil || !transient {
			t.Fatalf("evicted ticket should only trigger reconnect: %v/%v", err, detailErr)
		}
	case <-sender.frames:
		t.Fatal("stream skipped the evicted position and sent a later frame")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if runtime.tarp.replayReadFault.Load() != nil {
		t.Fatal("normal relay eviction fenced the store")
	}
	if _, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: "four"}); err != nil {
		t.Fatalf("live relay eviction left the current graph unavailable: %v", err)
	}
}

func TestNativeOrdinaryLiveTicketDetectsMissingRowInsideProvedRing(t *testing.T) {
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 2)
	ctx := t.Context()
	sub, err := runtime.log.SubscribeStreamWithTickets(1, nil, nil, runtime.tarp.peerLiveQueues.Reserve)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "retained"}}); err != nil {
		t.Fatal(err)
	}
	var ticket mutationlog.Entry
	select {
	case ticket = <-sub.Entries():
	case <-time.After(time.Second):
		t.Fatal("missing retained live ticket")
	}
	if err := runtime.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		batch.Delete(tarpEntryKey(gen, ticket.Seq))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, _, err = sub.ResolveDelivery(ctx, ticket)
	if !errors.Is(err, tarp.ErrNotFound) || runtime.tarp.replayReadFault.Load() == nil ||
		connect.CodeOf(replicationDeliveryReadError(err)) != connect.CodeUnavailable {
		t.Fatalf("missing proved relay row = %v, fault=%v", err, runtime.tarp.replayReadFault.Load())
	}
	if views := runtime.GraphStore().StorageObservation().GraphReadViews; views != 0 {
		t.Fatalf("failed relay lookup retained %d storage pins", views)
	}
}

func TestTarpReceiptRelayReadsValidatedEnvelopeAndRefusesMismatchedReference(t *testing.T) {
	cfg := durableRuntimeTestConfig("")
	cfg.BaselineCodec = &receiptBaselineTestCodec{}
	runtime, executor := openTarpReceiptTestRuntime(t, filepath.Join(t.TempDir(), "store"), cfg, true)
	value := bytes.Repeat([]byte{0xa1}, 256<<10)
	request := &pb.PutVerticesRequest{
		Vertices:       []*pb.Vertex{{Key: "receipt", Value: &pb.Vertex_Bytes{Bytes: value}}},
		ReceiptContext: publicReceiptContext(t, runtime, 0x57, 1),
	}
	if _, err := executor.PutVertices(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	refs := runtime.log.RetainedEntries()
	if len(refs) != 1 {
		t.Fatalf("retained %d references", len(refs))
	}
	ref := refs[0]
	reader, err := runtime.tarp.Pin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	entry, err := reader.Read(ref)
	if err != nil {
		t.Fatal(err)
	}
	mutation, ok := graphMutationFromLog(entry.Op)
	if !ok || len(mutation.GetOp().GetReplicatedReceiptVertexPut().GetItems()) != 1 {
		t.Fatalf("validated relay lost receipt projection: %T", entry.Op)
	}
	item := mutation.GetOp().GetReplicatedReceiptVertexPut().GetItems()[0]
	if !bytes.Equal(item.GetOriginal().GetBytes(), value) || !bytes.Equal(item.GetAccepted().GetLive().GetBytes(), value) ||
		!bytes.Equal(item.GetReceipt().GetOperationId(), request.ReceiptContext.OperationIds[0]) {
		t.Fatal("validated relay changed original or accepted Receipt payload")
	}

	// Keep the correct digest and physical sequence while replacing only the
	// certified origin position. Integrity alone cannot certify identity.
	identity := ref.Op.(relayOrigin)
	identity.Seq++
	ref.Op = identity
	if _, err := reader.Read(ref); err == nil || !strings.Contains(err.Error(), "differs from committed identity") {
		t.Fatalf("same-digest identity mismatch: %v", err)
	}
	if _, err := executor.GetVertex(t.Context(), &pb.GetVertexRequest{Key: "receipt"}); err == nil {
		t.Fatal("identity mismatch did not fence serving")
	}
}

func TestTarpRetainedRelayReferencesAcrossFailedAppendAndRetry(t *testing.T) {
	dir := t.TempDir()
	runtime, executor := openTarpTestRuntime(t, dir, 3)
	runtime.tarp.trackSearch = true
	stream, err := runtime.log.SubscribeStreamWithTickets(1, nil, nil, runtime.tarp.peerLiveQueues.Reserve)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	revision := func() uint64 {
		t.Helper()
		view, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = view.Close() }()
		return view.Revision
	}
	base := revision()
	if _, err := executor.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
		t.Fatal(err)
	}
	before := runtime.log.RetainedEntries()
	beforeBytes := assertPublishedRelayStorageBytes(t, runtime)
	if len(before) != 1 || revision() != base+1 {
		t.Fatalf("prepared write retained %d entries at revision %d", len(before), revision())
	}

	peer := hlc.NodeID{7}
	remote := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(time.Now().UnixNano(), peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "remote"}}}},
	}
	fault := errors.New("reject staged relay rows")
	stage := runtime.tarp.stage
	runtime.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		return &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: fault}
	}
	if err := executor.ApplyMutation(t.Context(), remote); !errors.Is(err, fault) {
		t.Fatalf("failed append = %v", err)
	}
	if got := runtime.log.RetainedEntries(); !slices.Equal(before, got) || revision() != base+1 {
		t.Fatalf("failed append changed ring or revision: %v, %d", got, revision())
	}
	if got := assertPublishedRelayStorageBytes(t, runtime); got != beforeBytes {
		t.Fatalf("failed append reported %d bytes, want prior %d", got, beforeBytes)
	}
	runtime.tarp.stage = stage
	if err := executor.ApplyMutation(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	refs := runtime.log.RetainedEntries()
	afterBytes := assertPublishedRelayStorageBytes(t, runtime)
	if len(refs) != 2 || refs[0] != before[0] || revision() != base+2 {
		t.Fatalf("retry retained %v at revision %d", refs, revision())
	}

	view, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })
	var digest [32]byte
	for i, origin := range []hlc.NodeID{runtime.clock.NodeID(), peer} {
		select {
		case ticket := <-stream.Entries():
			entry, deliver, err := stream.ResolveDelivery(t.Context(), ticket)
			if err != nil || !deliver {
				t.Fatalf("delivery = %t, %v", deliver, err)
			}
			raw, err := encodeRelayRecord(entry.Op, 0)
			if err != nil {
				t.Fatalf("live dispatch did not carry the full operation: %v", err)
			}
			record, err := view.Snapshot.Get(tarpEntryKey(view.Generation, entry.Seq))
			if err != nil || !bytes.Equal(record, append(bytes.Clone(digest[:]), raw...)) {
				t.Fatalf("relay record at position %d differs from the dispatched operation: %v", entry.Seq, err)
			}
			digest = tarpEntryDigest(digest, entry.Seq, raw)
			footer, err := view.Snapshot.Get(tarpSearchChangeKey(view.Generation, entry.Seq, 0))
			if err != nil || !bytes.HasSuffix(footer, digest[:]) {
				t.Fatalf("Search change at position %d lost the relay digest: %v", entry.Seq, err)
			}
			want := relayOrigin{Origin: origin, Seq: 1, Digest: digest, bytes: uint64(len(tarpEntryKey(view.Generation, entry.Seq)) + len(record))}
			if refs[i].Op != want || entry.Seq != uint64(i+1) || refs[i].Seq != entry.Seq || !refs[i].HLC.Equal(entry.HLC) {
				t.Fatalf("reference at position %d = %+v, want %+v", entry.Seq, refs[i], want)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing live operation %d", i+1)
		}
	}
	if err := view.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, _ = openTarpTestRuntime(t, dir, 3)
	if got := runtime.log.RetainedEntries(); !slices.Equal(refs, got) || revision() != base+2 {
		t.Fatalf("restored references = %v, revision %d", got, revision())
	}
	if got := assertPublishedRelayStorageBytes(t, runtime); got != afterBytes {
		t.Fatalf("restored suffix = %d bytes, want %d", got, afterBytes)
	}
}
