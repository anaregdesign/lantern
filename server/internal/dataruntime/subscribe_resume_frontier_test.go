package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"github.com/anaregdesign/tarp"
)

func TestCaptureSubscribeResumeFrontierRetainsOneCheckedCut(t *testing.T) {
	ctx := t.Context()
	rt, s := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	empty, err := s.CaptureSubscribeResumeFrontier(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if count, _ := empty.Witness(); count != 0 {
		t.Fatalf("fresh Origin count = %d", count)
	}
	_ = empty.Close()
	self, target := rt.NodeID(), hlc.NodeID{7}
	if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
		t.Fatal(err)
	}
	commitResumeTarget(t, s, target, 1)
	limit, _ := snapshotorigin.GraphStorageBytes(2)
	captured, err := s.CaptureSubscribeResumeFrontier(ctx, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = captured.Close() }()
	if got := rt.GraphStore().StorageObservation().GraphReadViews; got != 0 {
		t.Fatalf("borrowed GraphStore views after capture: %d", got)
	}

	commitResumeTarget(t, s, target, 2)
	requireResumeFrontierSequence(t, captured, self, 1)
	requireResumeFrontierSequence(t, captured, target, 1)
	if _, found, err := captured.Point(ctx, hlc.NodeID{6}); found || err != nil {
		t.Fatalf("uncommitted Origin = %t, %v", found, err)
	}
	if count, _ := captured.Witness(); count != 2 {
		t.Fatalf("captured Origin count = %d", count)
	}
	wantOrder := []hlc.NodeID{self, target}
	for range 2 {
		var seen int
		for row, err := range captured.Rows(ctx) {
			if err != nil || seen >= len(wantOrder) || row.LastSeq != 1 || row.Origin != wantOrder[seen] {
				t.Fatalf("row %d = %v, %v", seen, row, err)
			}
			seen++
		}
		if seen != 2 {
			t.Fatalf("rewound %d Origin rows", seen)
		}
	}

	if partial, err := s.CaptureSubscribeResumeFrontier(ctx, limit-1); partial != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("over-budget frontier = %v, %v", partial, err)
	}
	var checks int
	probe := resumeScanTestContext{Context: ctx, check: func() { checks++ }}
	fresh, err := s.CaptureSubscribeResumeFrontier(probe, limit)
	if err != nil {
		t.Fatal(err)
	}
	requireResumeFrontierSequence(t, fresh, target, 2)
	_ = fresh.Close()
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	remaining := checks / 2
	probe = resumeScanTestContext{Context: canceled, check: func() {
		remaining--
		if remaining == 0 {
			cancel()
		}
	}}
	if partial, err := s.CaptureSubscribeResumeFrontier(probe, limit); partial != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled frontier = %v, %v", partial, err)
	}
	if err := rt.tarp.db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		key := tarpOriginKey(gen, target)
		raw, err := snap.Get(key)
		if err != nil {
			return err
		}
		row, err := readTarpOrigin(raw, target)
		if err != nil {
			return err
		}
		row.LastHLC.Logical++
		batch.Put(key, encodeTarpOrigin(row.LastSeq, row.LastHLC))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if partial, err := s.CaptureSubscribeResumeFrontier(ctx, limit); partial != nil || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("unproved frontier = %v, %v", partial, err)
	}
	if got := rt.GraphStore().StorageObservation().GraphReadViews; got != 0 {
		t.Fatalf("failed captures retained %d GraphStore views", got)
	}
	requireResumeFrontierSequence(t, captured, target, 1)
}

func TestSubscribeResumeCursorBoundsInlineNativeFrontier(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	origin := func(i int) hlc.NodeID { return hlc.NodeID{0x81, byte(i)} }
	for i := range maxInlinePeerOrigins {
		commitResumeTarget(t, executor, origin(i), 1)
	}
	cursor, err := executor.SubscribeResumeCursorContext(ctx)
	if err != nil || len(cursor) != maxInlinePeerOrigins {
		t.Fatalf("inline frontier at limit has %d rows: %v", len(cursor), err)
	}
	for i := range maxInlinePeerOrigins {
		id := origin(i)
		if got := cursor[hex.EncodeToString(id[:])]; got != 2 {
			t.Fatalf("inline Origin %x next = %d, want 2", id, got)
		}
	}

	last := origin(maxInlinePeerOrigins)
	commitResumeTarget(t, executor, last, 1)
	commitResumeTarget(t, executor, last, 2)
	if cursor, err := executor.SubscribeResumeCursorContext(ctx); cursor != nil ||
		connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "counted Resume is required") {
		t.Fatalf("oversized inline frontier = %d rows, %v", len(cursor), err)
	}

	limit, _ := snapshotorigin.GraphStorageBytes(maxInlinePeerOrigins + 1)
	captured, err := executor.CaptureSubscribeResumeFrontier(ctx, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = captured.Close() }()
	var count int
	for row, err := range captured.Rows(ctx) {
		lastSeq := uint64(1)
		if row.Origin == last {
			lastSeq = 2
		}
		if err != nil || count > maxInlinePeerOrigins || row.Origin != origin(count) || row.LastSeq != lastSeq {
			t.Fatalf("counted row %d = %v, %v", count, row, err)
		}
		count++
	}
	if count != maxInlinePeerOrigins+1 {
		t.Fatalf("counted frontier has %d rows", count)
	}

	// Capacity cannot hide corruption in a later Origin. Its original proved
	// sequence remains available on the already sealed counted capture.
	if err := runtime.tarp.db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		key := tarpOriginKey(gen, last)
		raw, err := snap.Get(key)
		if err != nil {
			return err
		}
		row, err := readTarpOrigin(raw, last)
		if err != nil {
			return err
		}
		row.LastHLC.Logical++
		batch.Put(key, encodeTarpOrigin(row.LastSeq, row.LastHLC))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if cursor, err := executor.SubscribeResumeCursorContext(ctx); cursor != nil || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("corrupt oversized inline frontier = %d rows, %v", len(cursor), err)
	}
	if got := runtime.GraphStore().StorageObservation().GraphReadViews; got != 0 {
		t.Fatalf("frontier attempts retained %d GraphStore views", got)
	}
	requireResumeFrontierSequence(t, captured, last, 2)
}

func TestSubscribeResumeCursorPreservesStandaloneFrontier(t *testing.T) {
	executor := NewExecutor(nil)
	for i := range maxInlinePeerOrigins + 1 {
		id := hlc.NodeID{0x82, byte(i)}
		if !executor.origins.Record(id, 1, hlc.Timestamp{WallNs: 1, NodeID: id}) {
			t.Fatalf("standalone Origin %x was not recorded", id)
		}
	}
	cursor, err := executor.SubscribeResumeCursorContext(t.Context())
	if err != nil || len(cursor) != maxInlinePeerOrigins+1 {
		t.Fatalf("standalone frontier has %d rows: %v", len(cursor), err)
	}
}

func TestCaptureSubscribeResumeFrontierDiscardsReceiptFaultPrefix(t *testing.T) {
	ctx := t.Context()
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph"))
	config.NamespaceFormat = keyspace.Version
	rt, s, _ := newActivatedReceiptServiceWithConfig(t, config)
	target := hlc.NodeID{7}
	commitResumeTarget(t, s, target, 1)
	limit, _ := snapshotorigin.GraphStorageBytes(1)
	originalStage := rt.tarp.stage
	refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject ordinary Graph WAL")}
	rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if err := originalStage(ctx, gen, snap, batch, keys, writer); err != nil {
			return err
		}
		return refused
	}
	err := s.ApplyMutation(ctx, resumeFrontierMutation(s, target, 2))
	rt.tarp.stage = originalStage
	if !errors.Is(err, refused) {
		t.Fatalf("Graph WAL refusal = %v", err)
	}
	verify := func() {
		t.Helper()
		captured, err := s.CaptureSubscribeResumeFrontier(ctx, limit)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = captured.Close() }()
		requireResumeFrontierSequence(t, captured, target, 1)
	}
	verify()

	// Interrupt the exact Graph-first reader after the first row reaches
	// scratch. Its Receipt fallback must start with a new empty image.
	resets := 0
	captured, err := snapshotorigin.CaptureGraphOrigins(ctx, rt.tarp.db.Directory(), originRecoveryScratchPrefix, limit, func(appendRow func(hlc.NodeID, uint64) error, reset func() error) error {
		return s.visitSubscribeResumeOrigins(ctx, func(state OriginState) error {
			if err := appendRow(state.Origin, state.LastSeq); err != nil {
				return err
			}
			if resets == 0 {
				return connect.NewError(connect.CodeUnavailable, errors.New("interrupted Origin scan"))
			}
			return nil
		}, func() error {
			resets++
			return reset()
		}, nil)
	})
	if err != nil || resets != 1 {
		t.Fatalf("complete acknowledged fallback after %d resets: %v", resets, err)
	}
	defer func() { _ = captured.Close() }()
	requireResumeFrontierSequence(t, captured, target, 1)
	if err := rt.GraphStore().Close(); err != nil {
		t.Fatal(err)
	}
	verify()
}

func TestCaptureSubscribeResumeFrontierRejectsExhaustedSequence(t *testing.T) {
	ctx := t.Context()
	rt, s := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	first, exhausted := hlc.NodeID{2}, hlc.NodeID{3}
	if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
		t.Fatal(err)
	}
	// Seed a certified Origin proof at the sequence boundary without
	// synthesizing its already compacted mutation history.
	seed := func(id hlc.NodeID, sequence uint64) {
		t.Helper()
		stamp := rt.clock.Now()
		ack := *rt.tarp.acknowledgedOrigins.Load()
		if err := rt.tarp.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
			cut, err := rt.tarp.readCut(snap, gen)
			if err != nil {
				return err
			}
			_, path, err := traceTarpOriginProof(ctx, snap, gen, cut.originProof, id)
			if err != nil {
				return err
			}
			cut.originProof = path.stage(batch, gen, id, encodeTarpOrigin(sequence, stamp))
			cut.origins++
			ack.tarpOriginWitness = cut.originWitness()
			batch.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(keyspace.Version))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		rt.tarp.acknowledgedOrigins.Store(&ack)
	}
	seed(first, math.MaxUint64-1)
	limit, _ := snapshotorigin.GraphStorageBytes(3)
	last, err := s.CaptureSubscribeResumeFrontier(ctx, limit)
	if err != nil {
		t.Fatal(err)
	}
	requireResumeFrontierSequence(t, last, first, math.MaxUint64-1)
	_ = last.Close()
	seed(exhausted, math.MaxUint64)
	if captured, err := s.CaptureSubscribeResumeFrontier(ctx, limit); captured != nil ||
		connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), hex.EncodeToString(exhausted[:])) {
		t.Fatalf("exhausted Origin frontier = %v, %v", captured, err)
	}
	if cursor, err := s.SubscribeResumeCursorContext(t.Context()); cursor != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("legacy cursor accepted exhausted Origin = %v, %v", cursor, err)
	}
}

func requireResumeFrontierSequence(t *testing.T, spool *snapshotorigin.Spool, origin hlc.NodeID, expected uint64) {
	t.Helper()
	row, found, err := spool.Point(t.Context(), origin)
	if err != nil || !found || row.LastSeq != expected {
		t.Fatalf("Origin %x position = %v, %t, %v; want %d", origin, row, found, err, expected)
	}
}

func commitResumeTarget(t *testing.T, s *Executor, origin hlc.NodeID, seq uint64) {
	t.Helper()
	if err := s.ApplyMutation(t.Context(), resumeFrontierMutation(s, origin, seq)); err != nil {
		t.Fatal(err)
	}
}

func resumeFrontierMutation(s *Executor, origin hlc.NodeID, seq uint64) *pb.Mutation {
	return &pb.Mutation{
		NamespaceFormat: keyspace.Version, Origin: origin[:], Seq: seq,
		Hlc: newHLC(s.clock.Now().WallNs, origin),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: keyspace.DataPrefix + "target"},
		}}},
	}
}
