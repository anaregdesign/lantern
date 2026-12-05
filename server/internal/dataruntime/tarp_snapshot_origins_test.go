package dataruntime

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

func TestTarpGraphOriginUnionPreservesPinnedBaseAndReopens(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := openTarpTestRuntime(t, dir, 16)
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "kept"}}); err != nil {
		t.Fatal(err)
	}
	install := func(cutoffs map[string]uint64, stamp hlc.Timestamp) {
		t.Helper()
		finish, err := s.BeginSnapshotInstallChecked(ctx, func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ApplySnapshotWatermarks(cutoffs, stamp); err != nil {
			_ = finish(false)
			t.Fatal(err)
		}
		if err := finish(true); err != nil {
			t.Fatal(err)
		}
	}
	const history = 520
	makeID := func(n int) hlc.NodeID {
		var id hlc.NodeID
		binary.BigEndian.PutUint16(id[:], uint16(n))
		id[len(id)-1] = 0xab
		return id
	}
	baseInput := make(map[string]uint64, history)
	for i := range history {
		id := makeID(2 * (i + 1))
		baseInput[hex.EncodeToString(id[:])] = 10
	}
	oldStamp := rt.clock.Now()
	install(baseInput, oldStamp)
	old, err := rt.tarp.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	const baseCount = history + 1 // includes the local Vertex write
	advanceID := makeID(2 * tarpOriginChunkRows)
	dominatedID := makeID(2 * (tarpOriginChunkRows + 1))
	insertID := makeID(2*tarpOriginChunkRows + 1)
	zeroID := makeID(2*history + 1)
	newStamp := rt.clock.Now()
	advanceKey := hex.EncodeToString(advanceID[:])
	baseInput[advanceKey] = 11
	baseInput[strings.ToUpper(advanceKey)] = 12
	baseInput[hex.EncodeToString(dominatedID[:])] = 9
	baseInput[hex.EncodeToString(insertID[:])] = 3
	baseInput[hex.EncodeToString(zeroID[:])] = 0

	// The full remote vector overlaps the base, but only two changes should
	// be retained for publication. The next real install owns its own target.
	func() {
		target, err := rt.tarp.db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		defer target.Abort()
		cutoffs := make([]snapshotOriginCutoff, 0, len(baseInput))
		for encoded, seq := range baseInput {
			raw, err := hex.DecodeString(encoded)
			if err != nil {
				t.Fatal(err)
			}
			cutoffs = append(cutoffs, snapshotOriginCutoff{origin: hlc.NodeID(raw), seq: seq})
		}
		watermarks := newGraphSnapshotWatermarks(cutoffs, newStamp)
		pending := map[hlc.NodeID]snapshotPendingOrigin{
			advanceID:   {},
			dominatedID: {},
			rt.NodeID(): {},
		}
		union, err := rt.tarp.stageGraphOriginUnion(ctx, target, watermarks, pending, false)
		defer union.seal.closeRecovery()
		if err != nil || union.count != baseCount+1 {
			t.Fatalf("bounded origin union = %+v, err=%v", union, err)
		}
		if got := rt.OriginRecoveryScratchBytes(); got != (baseCount+union.count)*originRecoveryRecordBytes {
			t.Fatalf("active and staged Origin images reserved %d bytes", got)
		}
		if len(union.pending) != 3 ||
			union.pending[advanceID] != (snapshotPendingOrigin{cutoff: 12, advanced: true}) ||
			union.pending[dominatedID] != (snapshotPendingOrigin{cutoff: 9}) ||
			union.pending[rt.NodeID()] != (snapshotPendingOrigin{}) {
			t.Fatalf("pending evidence did not distinguish incoming cutoffs and actual advances: %+v", union.pending)
		}
		if &union.cutoffs[0] != &watermarks.cutoffs[0] || len(slices.Collect(union.advances.indices())) != 2 {
			t.Fatal("staging copied the cutoff vector or marked an unchanged Origin")
		}
		cut := s.publishedOriginsOn(old)
		if !union.base.matches(cut) {
			t.Fatal("staging lost the exact certified predecessor cut")
		}
		if next, ok := union.advance(advanceID); !ok || next != 12 {
			t.Fatalf("selected advance = %d/%t", next, ok)
		}
		if prior, err := cut.origin(ctx, advanceID); err != nil || prior != (originRow{seq: 10, hlc: oldStamp}) {
			t.Fatalf("selected base preceding advance = %+v/%v", prior, err)
		}
		if next, ok := union.advance(insertID); !ok || next != 3 {
			t.Fatalf("selected insertion = %d/%t", next, ok)
		}
		if prior, err := cut.origin(ctx, insertID); err != nil || prior != (originRow{}) {
			t.Fatalf("selected base preceding insertion = %+v/%v", prior, err)
		}
		for _, id := range []hlc.NodeID{dominatedID, zeroID, rt.NodeID()} {
			if next, ok := union.advance(id); ok || next != 0 {
				t.Fatalf("non-advancing Origin %x = %d/%t", id, next, ok)
			}
		}
		changed := *cut.acknowledged
		changed.count++
		cut.acknowledged = &changed
		if union.base.matches(cut) {
			t.Fatal("staging accepted a different acknowledged Origin witness")
		}
		target.Abort()
		union.seal.closeRecovery()
		if got := rt.OriginRecoveryScratchBytes(); got != baseCount*originRecoveryRecordBytes {
			t.Fatalf("aborted Origin image left %d bytes reserved for the active cut", got)
		}
		advanceSnapshotTestServiceRevision(t, rt.GraphStore())
		drifted, err := s.pinPublishedOrigins(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer drifted.close()
		if _, err := drifted.origin(ctx, advanceID); err != nil || union.base.matches(drifted) {
			t.Fatalf("staging accepted an advanced revision of the same Origin rows: %v", err)
		}
	}()
	s.origins.mu.Lock()
	s.origins.m[advanceID] = originRow{seq: ^uint64(0), hlc: oldStamp}
	s.origins.mu.Unlock()
	install(baseInput, newStamp)
	const selectedBytes = (baseCount + 1) * originRecoveryRecordBytes
	if got := rt.OriginRecoveryScratchBytes(); got != selectedBytes {
		t.Fatalf("selected Origin recovery bytes = %d, want %d", got, selectedBytes)
	}
	if got := s.LocalSeq(advanceID); got != 12 {
		t.Fatalf("published projection reused a stale snapshot sequence: %d", got)
	}
	assertRow := func(view *graphstore.ReadView, id hlc.NodeID, seq uint64, stamp hlc.Timestamp) {
		t.Helper()
		raw, err := view.Snapshot.Get(tarpOriginKey(view.Generation, id))
		if seq == 0 && errors.Is(err, tarp.ErrNotFound) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		row, err := readTarpOrigin(raw, id)
		if err != nil || row != (OriginState{Origin: id, LastSeq: seq, LastHLC: stamp}) {
			t.Fatalf("origin %x in generation %d = %+v, %v", id, view.Generation, row, err)
		}
	}
	assertRow(old, advanceID, 10, oldStamp)
	assertRow(old, insertID, 0, hlc.Timestamp{})
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if got := rt.OriginRecoveryScratchBytes(); got != 0 {
		t.Fatalf("runtime close left %d Origin recovery bytes reserved", got)
	}
	rt, s = openTarpTestRuntime(t, dir, 16)
	if got := rt.OriginRecoveryScratchBytes(); got != selectedBytes {
		t.Fatalf("reopened Origin recovery bytes = %d, want %d", got, selectedBytes)
	}
	if got := s.OriginStatesCount(); got != baseCount+1 || s.LocalSeq(advanceID) != 12 || s.LocalSeq(insertID) != 3 {
		t.Fatalf("reopened origin projection: count=%d advance=%d insert=%d", got, s.LocalSeq(advanceID), s.LocalSeq(insertID))
	}
	view, err := rt.tarp.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	if view.Generation == old.Generation {
		t.Fatal("reopen selected the prior generation")
	}
	assertRow(view, advanceID, 12, newStamp)
	assertRow(view, dominatedID, 10, oldStamp)
	assertRow(view, insertID, 3, newStamp)
	assertRow(view, zeroID, 0, hlc.Timestamp{})
}
