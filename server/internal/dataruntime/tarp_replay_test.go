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

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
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
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, s = openTarpTestRuntime(t, dir, 2)
	checkRefs()
	finalViews := make(chan uint64, 1)
	refBytes := uint64(unsafe.Sizeof(relayOrigin{}))
	budget, err := mutationlog.NewReplayBudget(2*(uint64(unsafe.Sizeof(mutationlog.Entry{}))+refBytes), refBytes)
	if err != nil {
		t.Fatal(err)
	}
	st, err := r.log.SubscribeStreamWithReplayBudget(1, func(entry mutationlog.Entry) bool {
		if entry.Seq == 2 {
			finalViews <- r.GraphStore().StorageObservation().GraphReadViews
		}
		return true
	}, budget)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := r.log.SubscribeStreamWithReplayBudget(2, nil, budget); !errors.Is(err, mutationlog.ErrReplayBudgetExceeded) {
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
	for i, key := range []string{"a", "b"} {
		if i == 1 {
			select {
			case views := <-finalViews:
				if views != 0 {
					t.Fatalf("delivery retained %d Graph views after decoding the final historical entry", views)
				}
			case <-time.After(time.Second):
				t.Fatal("final retained entry was not decoded")
			}
		}
		select {
		case e := <-st.Entries():
			m, ok := graphMutationFromLog(e.Op)
			if !ok {
				t.Fatalf("missing replay %s: %v", key, st.Err())
			}
			rows := m.GetOp().GetReplicatedPutVertices().GetEntries()
			if len(rows) != 1 || e.Seq != uint64(i+1) || rows[0].GetLive().GetKey() != key || !bytes.Equal(rows[0].GetLive().GetBytes(), payload) {
				t.Fatalf("wrong pinned payload at seq %d: %T", e.Seq, m.GetOp().GetOp())
			}
		case <-time.After(time.Second):
			t.Fatal("blocked replay")
		}
	}
	<-st.Done()
	if st.Err() != mutationlog.ErrGapped {
		t.Fatalf("wanted actual post-window gap, got %v", st.Err())
	}
	canceled, err := r.log.SubscribeStreamWithReplayBudget(4, nil, budget)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = canceled.Close() })
	if views := r.GraphStore().StorageObservation().GraphReadViews; views != 1 {
		t.Fatalf("blocked first historical delivery owns %d Graph views, want 1", views)
	}
	if err := canceled.Close(); err != nil {
		t.Fatal(err)
	}
	if views := r.GraphStore().StorageObservation().GraphReadViews; views != 0 {
		t.Fatalf("canceled historical delivery retained %d Graph views", views)
	}
}

func TestTarpRetainedRelayReadErrorFencesServing(t *testing.T) {
	r, s := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "store"), 3)
	if _, err := s.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "original"}}); err != nil {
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
	if err = r.log.VisitRetained(func(mutationlog.Entry) error { t.Fatal("corrupt entry delivered"); return nil }); err == nil {
		t.Fatal("corruption accepted")
	}
	if _, err = s.GetVertex(t.Context(), &pb.GetVertexRequest{Key: "original"}); err == nil {
		t.Fatal("corrupt history left public reads open")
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
	stream, err := runtime.log.SubscribeStream(1, nil)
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
	runtime.tarp.stage = stage
	if err := executor.ApplyMutation(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	refs := runtime.log.RetainedEntries()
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
		case entry := <-stream.Entries():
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
			want := relayOrigin{Origin: origin, Seq: 1, Digest: digest}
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
}
