package dataruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
)

func TestTarpLocalOriginalSurvivesRelayEviction(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	opts := mutationlog.Options{Capacity: 1}
	rt, executor := openByteBoundRelayGraph(t, dir, opts)
	putLocal := func(key string) {
		t.Helper()
		if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	putLocal("local")
	first := readTestRelayRetention(t, rt).cut
	if first.localOriginal.seq != 1 || first.localOriginal.digest == ([sha256.Size]byte{}) || first.localOriginal.digest == first.digest {
		t.Fatalf("first local Original = %+v, relay chain = %x", first.localOriginal, first.digest)
	}
	other := hlc.NodeID{0x32}
	if err := executor.ApplyMutation(ctx, &pb.Mutation{
		NamespaceFormat: keyspace.Version, Origin: other[:], Seq: 1, Hlc: newHLC(rt.clock.Now().WallNs, other),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: keyspace.DataPrefix + "remote"},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := executor.reclaimRelayMaintenanceTurn(ctx); err != nil {
		t.Fatal(err)
	}
	evicted := readTestRelayRetention(t, rt)
	if evicted.cut.first != 2 || evicted.physicalFirst != 2 || evicted.cut.localOriginal != first.localOriginal {
		t.Fatalf("retired local Original = %+v, want %+v after physical eviction", evicted, first.localOriginal)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, executor = openByteBoundRelayGraph(t, dir, opts)
	if got := readTestRelayRetention(t, rt); got != evicted || rt.tarp.acknowledgedOrigins.Load().localOriginal != first.localOriginal {
		t.Fatalf("reopened Original = %+v, persisted cut = %+v", got.cut.localOriginal, evicted)
	}
	putLocal("next-local")
	next := readTestRelayRetention(t, rt).cut.localOriginal
	if next.seq != 2 || next.digest == first.localOriginal.digest || next.digest == ([sha256.Size]byte{}) {
		t.Fatalf("next local Original = %+v, first %+v", next, first.localOriginal)
	}
}

func TestTarpLocalOriginalChecksRetainedOriginalOnStartup(t *testing.T) {
	ctx := t.Context()
	rt, executor := openByteBoundRelayGraph(t, t.TempDir(), mutationlog.Options{Capacity: 2})
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
		t.Fatal(err)
	}
	for _, alter := range []struct {
		name string
		run  func(*tarpLocalOriginal)
	}{
		{name: "frontier mismatch", run: func(original *tarpLocalOriginal) { original.seq++ }},
		{name: "Original mismatch", run: func(original *tarpLocalOriginal) { original.digest[0] ^= 1 }},
	} {
		t.Run(alter.name, func(t *testing.T) {
			cut := readTestRelayRetention(t, rt).cut
			t.Cleanup(func() {
				if err := rt.GraphStore().UpdateServiceRows(context.Background(), func(gen uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
					b.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(rt.tarp.namespace))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			tampered := cut
			alter.run(&tampered.localOriginal)
			if err := rt.GraphStore().UpdateServiceRows(ctx, func(gen uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
				b.Put(tarpServiceKey(gen, tarpRelayManifest), tampered.encode(rt.tarp.namespace))
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			restored, err := rt.tarp.resume(ctx, func(mutationlog.Entry) error { return nil }, 0)
			if restored.recovery != nil {
				restored.recovery.close()
			}
			if !errors.Is(err, errInvalidTarpLocalOriginal) {
				t.Fatalf("certifying inconsistent local Original returned %v", err)
			}
		})
	}
}

func TestTarpLocalOriginalReceiptIgnoresLocalProjection(t *testing.T) {
	original := wireReceiptVertexPutFixture(t)
	reprojected := *original
	reprojected.Accepted = nil
	witness := func(op *vertexPutReceiptEnvelope) tarpLocalOriginal {
		t.Helper()
		raw, err := encodeRelayRecord(op, 0)
		if err != nil {
			t.Fatal(err)
		}
		mutation, err := op.ReplicationMutation()
		if err != nil {
			t.Fatal(err)
		}
		result, err := tarpLocalOriginalForRecord(op, raw, mutation)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	want := witness(original)
	got := witness(&reprojected)
	if got != want || want.carry(original.OriginSeq) != want || want.carry(original.OriginSeq+1) != (tarpLocalOriginal{}) {
		t.Fatalf("exact witness changed with receiver projection or its rebase: %v, want %v", got, want)
	}
	reprojected.Receipts = slices.Clone(original.Receipts)
	for i := range reprojected.Receipts {
		reprojected.Receipts[i].DeadlineMillis++
	}
	changed := witness(&reprojected)
	if changed.seq != got.seq || changed.digest == got.digest {
		t.Fatalf("exact witness survived a change to the original receipt deadline: %v", got)
	}
}

func TestTarpLocalOriginalSnapshotDoesNotInventNewWitness(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, executor := openTarpTestRuntime(t, dir, 4)
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
		t.Fatal(err)
	}
	before := readTestRelayRetention(t, rt).cut.localOriginal
	install := func(id hlc.NodeID, seq uint64) {
		t.Helper()
		finish, err := executor.BeginSnapshotInstallChecked(ctx, func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = finish(false) }()
		if err := executor.ApplySnapshotWatermarks(map[string]uint64{hex.EncodeToString(id[:]): seq}, rt.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if err := finish(true); err != nil {
			t.Fatal(err)
		}
	}

	install(hlc.NodeID{0x38}, 1)
	cut := readTestRelayRetention(t, rt).cut
	if cut.first-1 != cut.last || cut.localOriginal != before || before.seq != 1 {
		t.Fatalf("Snapshot retaining the local point selected %+v, original %+v", cut, before)
	}

	install(rt.NodeID(), 2)
	if got := readTestRelayRetention(t, rt).cut.localOriginal; got != (tarpLocalOriginal{}) {
		t.Fatalf("Snapshot advancing the local point inferred a witness: %+v", got)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, _ = openTarpTestRuntime(t, dir, 4)
	if got := rt.tarp.acknowledgedOrigins.Load(); got.localSeq != 2 || got.localOriginal != (tarpLocalOriginal{}) {
		t.Fatalf("selected Snapshot-only Origin after restart = %+v", got)
	}
}
