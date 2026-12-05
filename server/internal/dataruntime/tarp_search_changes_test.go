package dataruntime

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

func BenchmarkTarpSearchSingleKeyChange(b *testing.B) {
	var batch tarp.WriteBatch
	baseline := tarpSearchCut{epoch: 1, first: 1}
	keys := []string{"bench:receipt:0123456789abcdef:steady:4324"}
	b.ReportAllocs()
	for b.Loop() {
		batch.Reset()
		if _, err := stageTarpSearchChanges(&batch, 1, baseline, [32]byte{}, keys); err != nil {
			b.Fatal(err)
		}
	}
}

func TestTarpSearchChangesFollowAtomicGraphCut(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	baseline := tarpSearchCut{epoch: 17, first: 1, digest: sha256.Sum256([]byte("base"))}
	var next tarpSearchCut
	keys := []string{"data:a", "data:" + strings.Repeat("a", searchChangeMaxKeyBytes-len("data:")), "data:b", "data:" + strings.Repeat("b", 40_000)}
	const journalBytes = 2 << 20
	before, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = before.Close() })

	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
		batch.Put(tarpServiceKey(gen, 99), []byte("graph-effect"))
		var err error
		next, err = stageTarpSearchChanges(batch, gen, baseline, sha256.Sum256([]byte("accepted")), keys)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := readTarpSearchCut(ctx, before.Snapshot, before.Generation); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("old cut saw new Search state: %v", err)
	}
	read := func() *graphstore.ReadView {
		t.Helper()
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		return view
	}
	after := read()
	cut, err := readTarpSearchCut(ctx, after.Snapshot, after.Generation)
	if err != nil || cut != next || cut.last != 1 || after.Revision != before.Revision+1 {
		t.Fatalf("unexpected search cut %v, %v", cut, err)
	}
	if effect, err := after.Snapshot.Get(tarpServiceKey(after.Generation, 99)); err != nil || string(effect) != "graph-effect" {
		t.Fatalf("missing accepted effect: %q, %v", effect, err)
	}
	var seen []string
	if err := visitTarpSearchChanges(ctx, after.Snapshot, after.Generation, cut, 0, baseline.digest, journalBytes, 4, func(seq uint64, key string) error {
		if seq != 1 {
			t.Fatalf("wrong accepted sequence: %d", seq)
		}
		seen = append(seen, key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen, keys) {
		t.Fatalf("unexpected changed identities: %d", len(seen))
	}

	testVisit := func(view *graphstore.ReadView, digest [sha256.Size]byte, maxBytes int) error {
		return visitTarpSearchChanges(ctx, view.Snapshot, view.Generation, cut, 0, digest, maxBytes, 4, func(uint64, string) error { return nil })
	}
	if err := testVisit(after, baseline.digest, 64<<10); !errors.Is(err, errTarpSearchCut) {
		t.Fatalf("expected byte budget failure: %v", err)
	}
	if err := testVisit(after, [sha256.Size]byte{2}, journalBytes); !errors.Is(err, errTarpSearchCut) {
		t.Fatalf("accepted unrelated source cut: %v", err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
		batch.Delete(tarpSearchChangeKey(gen, 1, 2))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := testVisit(read(), baseline.digest, journalBytes); !errors.Is(err, errTarpSearchCut) {
		t.Fatalf("accepted a missing change chunk: %v", err)
	}
	if err := testVisit(after, baseline.digest, journalBytes); err != nil {
		t.Fatalf("pinned previous cut became invalid: %v", err)
	}
}

func TestTarpSearchChangeRebuildBoundaryKeepsGraphCommit(t *testing.T) {
	ctx := t.Context()
	runtime, rpc := openTarpTestRuntime(t, t.TempDir(), 16)
	runtime.tarp.trackSearch = true
	key := strings.Repeat("k", searchChangeMaxKeyBytes+1)
	if _, err := rpc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
		t.Fatal(err)
	}
	if got, err := rpc.GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil || got.GetVertex().GetKey() != key {
		t.Fatalf("Graph lost the accepted Vertex: %v", err)
	}
	view, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	cut, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
	if err != nil || cut.last != 1 {
		t.Fatalf("Search did not advance with the Graph commit: %+v, %v", cut, err)
	}
	visit := func(uint64, string) error {
		t.Fatal("a rebuild boundary emitted a partial key list")
		return nil
	}
	if err := visitTarpSearchChanges(ctx, view.Snapshot, view.Generation, cut, 0, cut.digest, 8<<20, 10, visit); !errors.Is(err, errTarpSearchCut) {
		t.Fatalf("old Search base crossed an invalidation boundary: %v", err)
	}
	if err := visitTarpSearchChanges(ctx, view.Snapshot, view.Generation, cut, cut.last, cut.digest, 8<<20, 10, visit); err != nil {
		t.Fatalf("a rebuilt base must be able to certify the new cut: %v", err)
	}
}

func TestTarpSearchChangesTrackAcceptedGraphPostimages(t *testing.T) {
	ctx := t.Context()
	runtime, rpc := openTarpTestRuntime(t, t.TempDir(), 16)
	runtime.tarp.trackSearch = true
	view := func() *graphstore.ReadView {
		t.Helper()
		v, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = v.Close() })
		return v
	}
	if _, err := rpc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "seed"}}); err != nil {
		t.Fatal(err)
	}
	first := view()
	base, err := readTarpSearchCut(ctx, first.Snapshot, first.Generation)
	if err != nil || base.last != 1 {
		t.Fatalf("expected first indexed mutation, got %v %v", base, err)
	}
	if _, err := rpc.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "seed", Head: "implicit", Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	current := view()
	cut, err := readTarpSearchCut(ctx, current.Snapshot, current.Generation)
	if err != nil || cut.last != 2 {
		t.Fatalf("expected implicit endpoint to advance the source, got %v %v", cut, err)
	}
	var affected []string
	if err := visitTarpSearchChanges(ctx, current.Snapshot, current.Generation, cut, base.last, base.digest, 1024, 8, func(_ uint64, key string) error {
		affected = append(affected, key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(affected, []string{"implicit"}) {
		t.Fatalf("edge touched incorrect index identities: %v", affected)
	}
	if _, err := rpc.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "seed", Head: "implicit", Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	recent := view()
	if after, err := readTarpSearchCut(ctx, recent.Snapshot, recent.Generation); err != nil || after != cut {
		t.Fatalf("pure Edge update advanced the Search source: %v, %v", after, err)
	}
}

func TestTarpSearchJournalExactByteLimit(t *testing.T) {
	var batch tarp.WriteBatch
	const gen = 1
	keyBytes := uint64(len(tarpSearchChangeKey(gen, 1, 0)))
	publication := sha256.Sum256([]byte("first"))
	keyPrefix := strings.Repeat("n", searchChangeMaxKeyBytes-1)
	keys := make([]string, 7)
	for i := range keys {
		keys[i] = keyPrefix + string(rune('a'+i))
	}
	cut, err := stageTarpSearchChanges(&batch, gen, tarpSearchCut{epoch: gen, first: 1}, publication, keys)
	var scratch [binary.MaxVarintLen64]byte
	payloadBytes := searchChangeMaxKeyBytes + binary.PutUvarint(scratch[:], searchChangeMaxKeyBytes)
	want := keyBytes + searchChangeFooterBytes + uint64(len(keys))*(keyBytes+uint64(payloadBytes))
	if err != nil || cut.usage.keys != uint64(len(keys)) || cut.usage.bytes != want || batch.Len() != len(keys)+2 {
		t.Fatalf("exact retention usage = %+v, writes=%d, err=%v", cut, batch.Len(), err)
	}
	batch.Reset()
	next, err := stageTarpSearchChanges(&batch, gen, cut, sha256.Sum256([]byte("second")), []string{keyPrefix + "z"})
	if err != nil || next.last != 2 || next.first != 3 || next.retiring != 1 || next.usage != cut.usage ||
		next.digest == cut.digest || batch.Len() != 1 {
		t.Fatalf("byte overflow must replace the suffix with one marker: %+v, writes=%d, err=%v", next, batch.Len(), err)
	}
}
