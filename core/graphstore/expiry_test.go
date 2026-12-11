package graphstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

func TestReclaimExpiredWithEffectsObservesOnlyCommittedChunks(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1000, 0).UTC()
	stamp, high := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}
	key := func(i int) string { return fmt.Sprintf("expired:%03d", i) }
	barrier := func(k string) FloorKey[string] { return FloorKey[string]{Kind: VertexBarrier, Key: k} }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for i := 0; i <= expiryChunkRows; i++ {
			if err := rows.PutVertex(w, gen, key(i), Vertex[string]{HLC: stamp, Expiration: at}); err != nil {
				return err
			}
		}
		return rows.PutFloor(w, gen, barrier(key(0)), Floor{HLC: high})
	}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	seen := 0
	observe := func(effects ExpiryEffects[string]) {
		t.Helper()
		if len(effects.Vertices) == 0 || len(effects.Vertices) > expiryChunkRows {
			t.Fatalf("unbounded or empty callback: %d", len(effects.Vertices))
		}
		if err := db.WithReadView(func(view *ReadView) error {
			for _, v := range effects.Vertices {
				if v.Key != key(seen) || v.Metadata.HLC != stamp || !v.Metadata.Expiration.Equal(at) {
					t.Fatalf("unexpected committed expiry %+v at position %d", v, seen)
				}
				wantBefore, wantAfter := hlc.Timestamp{}, stamp
				if seen == 0 {
					wantBefore, wantAfter = high, high
				}
				if v.BarrierBefore != wantBefore || v.BarrierAfter != wantAfter {
					t.Fatalf("barrier transition = %v→%v, want %v→%v", v.BarrierBefore, v.BarrierAfter, wantBefore, wantAfter)
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, barrier(v.Key))
				if err != nil || !found || floor.HLC != wantAfter {
					t.Fatalf("callback observed the expiry before its floor committed: %+v/%t/%v", floor, found, err)
				}
				if _, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, v.Key); err != nil || found {
					t.Fatalf("callback saw a still-present Vertex: %t/%v", found, err)
				}
				seen++
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.ReclaimExpiredWithEffects(cancelled, db, at, func(effects ExpiryEffects[string]) {
		observe(effects)
		cancel()
	}); !errors.Is(err, context.Canceled) || seen != expiryChunkRows {
		t.Fatalf("interrupted reclamation = %v/%d", err, seen)
	}
	if err := rows.ReclaimExpiredWithEffects(ctx, db, at, observe); err != nil || seen != expiryChunkRows+1 {
		t.Fatalf("retry reclamation = %v/%d", err, seen)
	}
}

func TestDiscoverExpiryChunkDefersOverBudgetVertexValue(t *testing.T) {
	t.Run("encoded bytes", func(t *testing.T) {
		testDiscoverExpiryChunkVertexBudget(t, time.Time{})
	})
	t.Run("elapsed turn", func(t *testing.T) {
		testDiscoverExpiryChunkVertexBudget(t, time.Unix(1, 0))
	})
}

func testDiscoverExpiryChunkVertexBudget(t *testing.T, deadline time.Time) {
	t.Helper()
	ctx, directory := t.Context(), t.TempDir()
	db, err := Open(ctx, directory, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(7000, 0).UTC()
	first := "a"
	if deadline.IsZero() {
		first = strings.Repeat("a", expiryChunkBytes-vertexHeaderSize-120)
	}
	second := strings.Repeat("z", 64)
	secondVertex := Vertex[string]{Value: "second", HLC: hlc.Timestamp{WallNs: 2}, Expiration: at}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, first, Vertex[string]{HLC: hlc.Timestamp{WallNs: 1}, Expiration: at}),
			rows.PutVertex(w, gen, second, secondVertex),
		)
	}); err != nil {
		t.Fatal(err)
	}
	var firstKey, secondValue []byte
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		var err error
		firstKey, err = rows.vertexKey(gen, rowcodec.VertexMetadataFamily, first)
		if err != nil {
			return err
		}
		secondKey, err := rows.vertexKey(gen, rowcodec.VertexMetadataFamily, second)
		if err != nil {
			return err
		}
		secondValue, err = tarpstorage.GraphRecords.Verify(ctx, snap, secondKey, checkVertexHeaderSize)
		if err != nil {
			return err
		}
		keyCost := len(firstKey) + vertexHeaderSize + len(secondKey)
		if keyCost > expiryChunkBytes || (keyCost+len(secondValue) > expiryChunkBytes) != deadline.IsZero() {
			t.Fatal("fixture must hit only the selected budget")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A DATA read of the over-budget successor would fail its record checksum.
	restore := corruptDATAValue(t, directory, secondValue)
	before := db.CommittedRevision()
	plan, err := rows.DiscoverExpiryChunkUntil(ctx, db, at, ExpiryCursor{}, deadline)
	if err != nil || plan.scanned != 1 || len(plan.rows) != 1 || !bytes.Equal(plan.next.after, firstKey) ||
		plan.Next().after != nil || db.CommittedRevision() != before {
		t.Fatalf("discovery read past its admitted page: scanned=%d candidates=%d err=%v", plan.scanned, len(plan.rows), err)
	}
	restore()
	cursor, effects, err := rows.ReclaimExpiredChunk(ctx, db, at, plan)
	if err != nil || len(effects.Vertices) != 1 || effects.Vertices[0].Key != first {
		t.Fatalf("commit first page: %d effects, %v", len(effects.Vertices), err)
	}
	plan, err = rows.DiscoverExpiryChunk(ctx, db, at, cursor)
	if err != nil || plan.scanned != 1 || len(plan.rows) != 1 {
		t.Fatalf("resume successor: scanned=%d, candidates=%d, err=%v", plan.scanned, len(plan.rows), err)
	}
	_, effects, err = rows.ReclaimExpiredChunk(ctx, db, at, plan)
	if err != nil || len(effects.Vertices) != 1 || effects.Vertices[0].Key != second ||
		effects.Vertices[0].Metadata.HLC != secondVertex.HLC {
		t.Fatalf("commit resumed page: %d effects, %v", len(effects.Vertices), err)
	}
}

func TestDiscoverEdgeExpiryAdmitsSelectedSourceScope(t *testing.T) {
	ctx, node := t.Context(), hlc.NodeID{1}
	db, err := Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	first := EdgeKey[string]{Tail: "a\x00", Head: strings.Repeat("\x00", 72<<10)}
	second := EdgeKey[string]{Tail: "b\x00", Head: strings.Repeat("\x00", 136<<10)}
	gen := db.head.active
	firstKey, firstIncoming, err := rows.edgeKeys(gen, first)
	if err != nil {
		t.Fatal(err)
	}
	secondKey, secondIncoming, err := rows.edgeKeys(gen, second)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := rows.edgeTuple(gen, rowcodec.EdgeFamily, second)
	if err != nil {
		t.Fatal(err)
	}
	firstEdge := Edge{HLC: hlc.Timestamp{WallNs: 2, NodeID: node}}
	secondEdge := Edge{HLC: hlc.Timestamp{WallNs: 3, NodeID: node}}
	debt := sourceRetirementDebt{edge: pair, incarnation: 1, lastOrdinal: 1, pairs: 1}
	var batch tarp.WriteBatch
	retired, _, _ := stageRetiredSourceFixture(t, &batch, &debt, node)
	putSourceRetirementFixture(t, &batch, gen, debt)
	batch.Put(firstKey, encodeEdge(firstEdge))
	batch.Put(firstIncoming, nil)
	batch.Put(secondKey, encodeScopedEdge(selectedSourceHeader{edge: secondEdge, incarnation: 2, revision: 2}))
	batch.Put(secondIncoming, nil)
	next := db.head
	next.sourceRetirement = gen
	if err := next.advance(); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(next, &batch); err != nil {
		t.Fatal(err)
	}

	at := time.Unix(7000, 0).UTC()
	start := ExpiryCursor{generation: gen, family: 2}
	if err := db.WithReadView(func(pin *ReadView) error {
		plan, err := rows.DiscoverExpiryChunk(ctx, db, at, start)
		if err != nil || plan.ScannedEdges() != 1 || len(plan.rows) != 1 ||
			!bytes.Equal(plan.next.after, firstKey) || plan.Next().after != nil || db.CommittedRevision() != next.revision {
			t.Fatalf("the second Source scope should wait for its own page: scanned=%d, candidates=%d, err=%v",
				plan.ScannedEdges(), len(plan.rows), err)
		}
		cursor, effects, err := rows.ReclaimExpiredChunk(ctx, db, at, plan)
		if err != nil || len(effects.Edges) != 1 || effects.Edges[0].Key != first || !bytes.Equal(cursor.after, firstKey) {
			t.Fatalf("commit first Edge page: %d effects, %v", len(effects.Edges), err)
		}
		plan, err = rows.DiscoverExpiryChunk(ctx, db, at, cursor)
		if err != nil || plan.ScannedEdges() != 1 || len(plan.rows) != 1 ||
			!bytes.Equal(plan.next.after, secondKey) || !bytes.Equal(plan.Next().after, firstKey) {
			t.Fatalf("the wide selected scope must progress without its retired Source: scanned=%d, candidates=%d, err=%v",
				plan.ScannedEdges(), len(plan.rows), err)
		}
		refusal := errors.New("reject second expiry page")
		retry, refused, _, err := rows.ReclaimExpiredChunkChecked(ctx, db, at, plan, TombstoneWitnesses{},
			func(uint64, *tarp.Snapshot, ExpiryEffects[string]) error { return refusal })
		if !errors.Is(err, refusal) || len(refused.Edges) != 0 || !bytes.Equal(retry.after, cursor.after) ||
			db.CommittedRevision() != next.revision+1 {
			t.Fatalf("refused expiry moved its cursor or revision: %d effects, %v", len(refused.Edges), err)
		}
		plan, err = rows.DiscoverExpiryChunk(ctx, db, at, retry)
		if err != nil || !plan.Pending() {
			t.Fatalf("rejected Edge did not stay due: %v", err)
		}
		_, effects, err = rows.ReclaimExpiredChunk(ctx, db, at, plan)
		if err != nil || len(effects.Edges) != 1 || effects.Edges[0].Key != second ||
			effects.Edges[0].BarrierAfter != secondEdge.HLC || db.CommittedRevision() != next.revision+2 {
			t.Fatalf("commit resumed Edge page: %d effects, %v", len(effects.Edges), err)
		}
		for key, want := range map[EdgeKey[string]]Edge{first: firstEdge, second: secondEdge} {
			if old, found, err := rows.GetEdge(pin.Snapshot, gen, key); err != nil || !found || old != want {
				t.Fatalf("old pin lost Edge header: %+v, %t, %v", old, found, err)
			}
		}
		return db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			if _, found, err := rows.GetEdge(snap, gen, second); err != nil || found {
				t.Fatalf("retired Source blocked expiry of the selected Edge: %t, %v", found, err)
			}
			_, err := tarpstorage.GraphRecords.Verify(ctx, snap, retired, checkSourceValueWidth)
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverSourceExpiryBoundsRetiredScopes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		scopes     int
		keyPadding int
		firstPage  int
	}{
		{"rows", expiryChunkRows + 1, 0, expiryChunkRows},
		{"bytes", 2, expiryChunkBytes / 8, 1},
		{"wide first scope", 2, expiryChunkBytes, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, node := t.Context(), hlc.NodeID{1}
			db, err := Open(ctx, t.TempDir(), node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			gen := db.head.active
			debts := make([]sourceRetirementDebt, tc.scopes)
			var batch tarp.WriteBatch
			var retiredBytes uint64
			pad := strings.Repeat("x", tc.keyPadding)
			for i := range debts {
				debts[i] = sourceRetirementDebt{
					edge: rowcodec.EdgeTuple{
						Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: gen, Family: rowcodec.EdgeFamily},
						Tail:   "a", Head: fmt.Sprintf("%03d%s", i, pad),
					},
					incarnation: 1, lastOrdinal: 1, pairs: 1,
				}
				stageRetiredSourceFixture(t, &batch, &debts[i], node)
				retiredBytes += debts[i].encodedBytes
			}
			putSourceRetirementFixture(t, &batch, gen, debts...)
			var deferred tarp.Entry
			if tc.name == "bytes" {
				// Refuse the second descriptor before touching its invalid DATA.
				deferred, err = debts[1].descriptor()
				if err != nil {
					t.Fatal(err)
				}
				batch.Put(deferred.Key, []byte{0})
			}
			next := db.head
			next.sourceRetirement = gen
			if err := next.advance(); err != nil {
				t.Fatal(err)
			}
			if err := db.commit(next, &batch); err != nil {
				t.Fatal(err)
			}
			at := time.Unix(7000, 0).UTC()
			key := EdgeKey[string]{Tail: "z", Head: "due"}
			source := Source{Weight: 2, HLC: hlc.Timestamp{WallNs: 3, NodeID: node}, Expiration: at}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				return putResetForTest(rows, w, gen, key, Edge{HLC: source.HLC}, source)
			}); err != nil {
				t.Fatal(err)
			}
			before := db.CommittedRevision()
			vertices, err := rows.DiscoverExpiryChunk(ctx, db, at, ExpiryCursor{})
			if err != nil || vertices.Pending() {
				t.Fatalf("unexpected Vertex expiry: pending %t, %v", vertices.Pending(), err)
			}
			start := vertices.Next()
			first, err := rows.DiscoverExpiryChunk(ctx, db, at, start)
			if err != nil || first.Pending() || first.ScannedSources() != 0 || first.Next().family != start.family {
				t.Fatalf("retired-only page reached a selected Source: pending %t, scanned %d, family %d, %v",
					first.Pending(), first.ScannedSources(), first.Next().family, err)
			}
			scope := debts[tc.firstPage-1]
			prefix, err := rowcodec.SourceScopePrefix(scope.edge, rowcodec.SourceFamily, scope.incarnation)
			if err != nil {
				t.Fatal(err)
			}
			_, want := tarp.PrefixRange(prefix)
			if !bytes.Equal(first.Next().after, want) || db.CommittedRevision() != before {
				t.Fatal("retired-only page neither resumed after the last admitted scope nor kept the revision")
			}
			cursor := first.Next()
			if deferred.Key != nil {
				invalid, err := rows.DiscoverExpiryChunk(ctx, db, at, cursor)
				if !errors.Is(err, ErrInvalidManifest) || !bytes.Equal(invalid.Next().after, cursor.after) ||
					db.CommittedRevision() != before {
					t.Fatalf("admitted invalid descriptor changed the cut: %v", err)
				}
				var repair tarp.WriteBatch
				repair.Put(deferred.Key, deferred.Value)
				next := db.head
				if err := next.advance(); err != nil {
					t.Fatal(err)
				}
				if err := db.commit(next, &repair); err != nil {
					t.Fatal(err)
				}
				before = db.CommittedRevision()
			}
			plan, err := rows.DiscoverExpiryChunk(ctx, db, at, cursor)
			if tc.keyPadding >= expiryChunkBytes {
				if err != nil || plan.Pending() || plan.Next().family != start.family {
					t.Fatalf("second wide scope did not get its own page: %t, family %d, %v", plan.Pending(), plan.Next().family, err)
				}
				cursor = plan.Next()
				plan, err = rows.DiscoverExpiryChunk(ctx, db, at, cursor)
			}
			if err != nil || !plan.Pending() || plan.ScannedSources() != 1 ||
				!bytes.Equal(plan.Next().after, cursor.after) || db.CommittedRevision() != before {
				t.Fatalf("resumed Source discovery: pending %t, scanned %d, %v", plan.Pending(), plan.ScannedSources(), err)
			}
			if err := db.WithReadView(func(pin *ReadView) error {
				refusal := errors.New("refuse this expiry")
				retry, effects, _, err := rows.ReclaimExpiredChunkChecked(ctx, db, at, plan, TombstoneWitnesses{},
					func(uint64, *tarp.Snapshot, ExpiryEffects[string]) error { return refusal })
				if !errors.Is(err, refusal) || len(effects.Sources) != 0 || !bytes.Equal(retry.after, cursor.after) ||
					retry.family != start.family || !retry.afterSourceScope || db.CommittedRevision() != before {
					t.Fatalf("refused expiry advanced: family %d, effects %+v, %v", retry.family, effects.Sources, err)
				}
				plan, err = rows.DiscoverExpiryChunk(ctx, db, at, retry)
				if err != nil || !plan.Pending() {
					t.Fatalf("refused Source did not stay due: %v", err)
				}
				_, effects, err = rows.ReclaimExpiredChunk(ctx, db, at, plan)
				if err != nil || len(effects.Sources) != 1 ||
					effects.Sources[0] != (SourceExpiry[string]{Key: key, Source: SourceEntry{Source: source}}) ||
					db.CommittedRevision() != before+1 {
					t.Fatalf("resumed expiry affected the wrong rows: %+v, %v", effects.Sources, err)
				}
				old, found, err := rows.GetSource(pin.Snapshot, gen, key, SourceID{})
				if err != nil || !found || !old.Equal(source) {
					t.Fatalf("old pin lost its Source preimage: %+v, %t, %v", old, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				if _, found, err := rows.GetSource(snap, gen, key, SourceID{}); err != nil || found {
					t.Fatalf("resumed expiry kept the selected Source: %t, %v", found, err)
				}
				ledger, err := readSourceRetirementLedger(ctx, snap, db.head)
				if err != nil || ledger.scopes != uint64(tc.scopes) || ledger.pairs != uint64(tc.scopes) || ledger.encodedBytes != retiredBytes {
					t.Fatalf("Source expiry changed detached debt: %+v, %v", ledger, err)
				}
				return ledger.visitRows(ctx, snap, nil)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDiscoverSourceExpiryDefersRetirementEdgeCheck(t *testing.T) {
	ctx, node := t.Context(), hlc.NodeID{1}
	db, err := Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	gen := db.head.active
	var batch tarp.WriteBatch
	debts := make([]sourceRetirementDebt, 0, 2)
	for _, key := range []EdgeKey[string]{
		{Tail: "a", Head: strings.Repeat("x", 150<<10)},
		{Tail: "c\x00", Head: strings.Repeat("x", 60<<10)},
	} {
		edge, err := rows.edgeTuple(gen, rowcodec.EdgeFamily, key)
		if err != nil {
			t.Fatal(err)
		}
		debt := sourceRetirementDebt{edge: edge, incarnation: 1, lastOrdinal: 1, pairs: 1}
		stageRetiredSourceFixture(t, &batch, &debt, node)
		debts = append(debts, debt)
	}
	putSourceRetirementFixture(t, &batch, gen, debts...)
	contradiction, err := rowcodec.EncodeEdgeKey(debts[1].edge)
	if err != nil {
		t.Fatal(err)
	}
	header := selectedSourceHeader{edge: Edge{LastOrdinal: 1}, incarnation: 1, revision: 1, sourcePairs: 1}
	batch.Put(contradiction, encodeScopedEdge(header))
	next := db.head
	next.sourceRetirement = gen
	if err := next.advance(); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(next, &batch); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(7000, 0).UTC()
	due := EdgeKey[string]{Tail: "b", Head: "due"}
	source := Source{Weight: 2, HLC: hlc.Timestamp{WallNs: 3, NodeID: node}, Expiration: at}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return putResetForTest(rows, w, gen, due, Edge{HLC: source.HLC}, source)
	}); err != nil {
		t.Fatal(err)
	}

	revision := db.CommittedRevision()
	start := ExpiryCursor{generation: gen, family: 1}
	plan, err := rows.DiscoverExpiryChunk(ctx, db, at, start)
	cursor := plan.Next()
	firstScope, prefixErr := rowcodec.SourceScopePrefix(debts[0].edge, rowcodec.SourceFamily, debts[0].incarnation)
	if prefixErr != nil {
		t.Fatal(prefixErr)
	}
	_, afterFirst := tarp.PrefixRange(firstScope)
	if err != nil || plan.Pending() || cursor.family != start.family || !cursor.afterSourceScope ||
		!bytes.Equal(cursor.after, afterFirst) || db.CommittedRevision() != revision {
		t.Fatalf("discovery crossed its admitted retirement scope: pending=%t, family=%d, err=%v", plan.Pending(), cursor.family, err)
	}
	rejected, err := rows.DiscoverExpiryChunk(ctx, db, at, cursor)
	if !errors.Is(err, ErrInvalidManifest) || rejected.Pending() || !bytes.Equal(rejected.Next().after, cursor.after) ||
		db.CommittedRevision() != revision {
		t.Fatalf("the admitted Edge still selecting retired Sources did not refuse the page: %v", err)
	}

	// A different incarnation no longer selects the retired Source. The
	// primary in the gap between the two scopes must still be discovered.
	var repair tarp.WriteBatch
	header = selectedSourceHeader{edge: header.edge, incarnation: 2, revision: db.head.revision + 1}
	repair.Put(contradiction, encodeScopedEdge(header))
	next = db.head
	if err := next.advance(); err != nil {
		t.Fatal(err)
	}
	if err := db.commit(next, &repair); err != nil {
		t.Fatal(err)
	}
	plan, err = rows.DiscoverExpiryChunk(ctx, db, at, cursor)
	if err != nil || !plan.Pending() || plan.ScannedSources() != 1 {
		t.Fatalf("same cursor did not discover the primary between retired scopes: scanned=%d, err=%v", plan.ScannedSources(), err)
	}
	_, effects, err := rows.ReclaimExpiredChunk(ctx, db, at, plan)
	if err != nil || len(effects.Sources) != 1 ||
		effects.Sources[0] != (SourceExpiry[string]{Key: due, Source: SourceEntry{Source: source}}) ||
		db.CommittedRevision() != next.revision+1 {
		t.Fatalf("resumed page did not commit exactly the due Source: %+v, %v", effects.Sources, err)
	}
}

func TestReclaimCertifiedSourceExpirySelectsExactPair(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tailBytes   int
		prepareRuns int
		damageOrder string
		retire      bool
	}{
		{name: "ordinary", tailBytes: 512 << 10, prepareRuns: 1},
		{name: "staged wide first row", tailBytes: 1536 << 10, prepareRuns: 2},
		{name: "missing companion", prepareRuns: 1, damageOrder: "missing"},
		{name: "nonempty companion", prepareRuns: 1, damageOrder: "nonempty"},
		{name: "scope detached on the writer cut", retire: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
			options := tarp.Options{MaxRecordBytes: 2 << 20, TargetSegmentBytes: 3 << 20}
			raw, err := tarp.Open(dir, options)
			if err != nil {
				t.Fatal(err)
			}
			db, err := openDB(ctx, raw, dir, node, options, true)
			if err != nil {
				_ = raw.Close()
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			cutoff := time.Unix(7100, 0).UTC()
			key := EdgeKey[string]{Tail: "data:tail" + strings.Repeat("x", tc.tailBytes), Head: "data:head\x00"}
			id := SourceID{ContribID: [24]byte{1}}
			edge := Edge{HLC: hlc.Timestamp{WallNs: 1, NodeID: node}}
			if tc.retire {
				edge.LastOrdinal = expiryChunkRows - 1
			}
			live := Source{Weight: 3, HLC: edge.HLC}
			due := Source{Weight: 7, HLC: hlc.Timestamp{WallNs: 2, NodeID: node}, Expiration: cutoff}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				for _, endpoint := range [...]string{key.Tail, key.Head} {
					if err := rows.PutVertex(w, gen, endpoint, Vertex[string]{Value: "live"}); err != nil {
						return err
					}
				}
				if err := rows.StageEdgeSources(ctx, w, key, nil, &edge, func(edits *EdgeSourceEdits) error {
					for ordinal := uint64(1); ordinal <= edge.LastOrdinal; ordinal++ {
						if err := edits.Replace(SourceID{Ordinal: ordinal}, nil, &live); err != nil {
							return err
						}
					}
					return errors.Join(edits.Replace(SourceID{}, nil, &live), edits.Replace(id, nil, &due))
				}); err != nil {
					return err
				}
				return errors.Join(rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			selected, err := rows.SelectedEdgeSources(ctx, old, key)
			if err != nil || !selected.found || selected.header.sourcePairs != edge.LastOrdinal+2 {
				t.Fatalf("original Source scope = %+v/%v", selected.header, err)
			}
			tuple, err := selected.sourceTuple(id)
			if err != nil {
				t.Fatal(err)
			}
			order, err := tuple.OrderKey(due.HLC)
			if err != nil {
				t.Fatal(err)
			}
			vertices, err := rows.DiscoverExpiryChunk(ctx, db, cutoff, ExpiryCursor{})
			if err != nil || vertices.Pending() {
				t.Fatalf("unexpected Vertex work: %t/%v", vertices.Pending(), err)
			}
			plan, err := rows.DiscoverExpiryChunk(ctx, db, cutoff, vertices.Next())
			if err != nil {
				t.Fatal(err)
			}
			for !plan.Pending() && !plan.Next().Done() {
				plan, err = rows.DiscoverExpiryChunk(ctx, db, cutoff, plan.Next())
				if err != nil {
					t.Fatal(err)
				}
			}
			if plan.family != rowcodec.SourceFamily || len(plan.rows) != 1 {
				t.Fatalf("Source page = family %d, %d candidates", plan.family, len(plan.rows))
			}
			if tc.retire {
				before := EdgeEntry[string]{Key: key, Edge: edge}
				proof, err := rows.prepareWholeEdgeSourceRetirement(ctx, old, before, cutoff)
				if err != nil || proof == nil {
					t.Fatalf("retire the selected Source scope: %v", err)
				}
				if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, w Writer) error {
					return rows.StageMaskedEdgeSourceRetirement(ctx, w, before, proof, nil, nil)
				}); err != nil {
					t.Fatal(err)
				}
				retired := db.head
				_, effects, _, err := rows.ReclaimExpiredChunkChecked(ctx, db, cutoff, plan, TombstoneWitnesses{}, nil)
				if err != nil || len(effects.Sources) != 0 || db.head != retired || retired.sourceRetirement != old.Generation {
					t.Fatalf("expiry of a detached Source published an effect: %d effects, %v", len(effects.Sources), err)
				}
				if err := db.WithReadView(func(view *ReadView) error {
					raw, err := tarpstorage.GraphRecords.Read(ctx, view.Snapshot, plan.rows[0].Key, checkSourceValueWidth)
					if err != nil || !bytes.Equal(raw, plan.rows[0].Value) {
						t.Fatalf("detached primary changed: %v", err)
					}
					present, err := rowcodec.ReadEmpty(ctx, view.Snapshot, order, "retired Source order row")
					if err != nil || !present {
						t.Fatalf("detached companion changed: %t/%v", present, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return
			}
			want := SourceExpiry[string]{Key: key, Source: SourceEntry{ID: id, Source: due}}
			refusal := &tarp.OpError{Operation: "test Source expiry", Phase: "prepare", Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
			wantRefusal := error(refusal)
			switch tc.damageOrder {
			case "missing":
				err = raw.Delete(order)
				wantRefusal = ErrInvalidRow
			case "nonempty":
				err = raw.Put(order, []byte("corrupt order DATA"))
				wantRefusal = ErrInvalidRow
			}
			if err != nil {
				t.Fatal(err)
			}
			prepareRuns := 0
			apply := func(reject bool) (ExpiryCursor, ExpiryEffects[string], error) {
				next, effects, _, err := rows.ReclaimExpiredChunkChecked(ctx, db, cutoff, plan, TombstoneWitnesses{},
					func(_ uint64, _ *tarp.Snapshot, effects ExpiryEffects[string]) error {
						prepareRuns++
						if len(effects.Sources) != 1 || effects.Sources[0] != want {
							t.Fatalf("preparation %d returned %d effects or the wrong Source", prepareRuns, len(effects.Sources))
						}
						if reject && prepareRuns == tc.prepareRuns && tc.damageOrder == "" {
							return refusal
						}
						return nil
					})
				return next, effects, err
			}
			retry, effects, err := apply(true)
			wantRuns := tc.prepareRuns
			if tc.damageOrder != "" {
				wantRuns = 0
			}
			if !errors.Is(err, wantRefusal) || prepareRuns != wantRuns || len(effects.Sources) != 0 || db.CommittedRevision() != old.Revision ||
				retry.generation != plan.start.generation || retry.family != plan.start.family || !bytes.Equal(retry.after, plan.start.after) {
				t.Fatalf("refused Source page: preparations=%d, effects=%d, rev=%d, err=%v", prepareRuns, len(effects.Sources), db.CommittedRevision(), err)
			}
			if tc.damageOrder != "" {
				if err := raw.Put(order, nil); err != nil {
					t.Fatal(err)
				}
			}
			inputBefore := db.graphInput
			prepareRuns = 0
			_, effects, err = apply(false)
			if err != nil || prepareRuns != tc.prepareRuns || len(effects.Sources) != 1 || effects.Sources[0] != want ||
				db.CommittedRevision() != old.Revision+1 {
				t.Fatalf("retried Source page: preparations=%d, effects=%d, rev=%d, err=%v", prepareRuns, len(effects.Sources), db.CommittedRevision(), err)
			}
			if tc.tailBytes != 0 && db.graphInput-inputBefore > 3*uint64(len(plan.rows[0].Key))+512 {
				t.Fatalf("Source expiry wrote more than the primary, order and census: %d bytes", db.graphInput-inputBefore)
			}
			check := func(view *ReadView, present bool) error {
				t.Helper()
				before := selected.header
				if !present {
					before.revision, before.sourcePairs = old.Revision+1, 1
				}
				actual, err := rows.SelectedEdgeSources(ctx, view, key)
				if err != nil || !actual.found || actual.header != before {
					t.Fatalf("Source census with original=%t: %+v/%v", present, actual.header, err)
				}
				got, found, err := rows.GetSelectedSource(ctx, view, key, id)
				if err != nil || found != present || found && got != due {
					t.Fatalf("Source primary with original=%t: %+v/%t/%v", present, got, found, err)
				}
				companion, err := rowcodec.ReadEmpty(ctx, view.Snapshot, order, "Source order row")
				if err != nil || companion != present {
					t.Fatalf("Source order with original=%t: %t/%v", present, companion, err)
				}
				return rows.CheckIncomingEdge(view.Snapshot, view.Generation, key)
			}
			if err := check(old, true); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *ReadView) error { return check(view, false) }); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(old.Close(), db.Close()); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenExisting(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			if err := reopened.WithReadView(func(view *ReadView) error { return check(view, false) }); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReclaimExpiredChunkSharesStagedVolumeAfterPriorProgress(t *testing.T) {
	ctx, directory := t.Context(), t.TempDir()
	node := hlc.NodeID{1}
	options := tarp.Options{MaxRecordBytes: 2 << 20, TargetSegmentBytes: 3 << 20}
	raw, err := tarp.Open(directory, options)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(ctx, raw, directory, node, options, true)
	if err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(7000, 0).UTC()
	firstDue := at.Add(-time.Second)
	shortKey, wideKey := "first", strings.Repeat("z", 1536<<10)
	stamp := hlc.Timestamp{WallNs: 1, NodeID: node}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, shortKey, Vertex[string]{HLC: stamp, Expiration: firstDue}),
			rows.PutVertex(w, gen, wideKey, Vertex[string]{HLC: stamp, Expiration: at}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	var witness TombstoneWitnesses
	if err := db.WithReadView(func(view *ReadView) error {
		vertex, vertexErr := view.VertexTombstoneWitness(ctx)
		contribution, contributionErr := view.ContributionTombstoneWitness(ctx)
		edge, edgeErr := view.EdgeTombstoneWitness(ctx)
		witness = TombstoneWitnesses{Vertex: vertex, Contribution: contribution, Edge: edge}
		return errors.Join(vertexErr, contributionErr, edgeErr)
	}); err != nil || !witness.Vertex.Certified() || !witness.Contribution.Certified() || !witness.Edge.Certified() {
		t.Fatalf("initial witness = %+v, err = %v", witness, err)
	}

	const capacity = 32 << 20
	budget := scratch.NewVolumeBudget(capacity)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	connection, err := dir.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	hold := func(available uint64) *scratch.VolumeLease {
		t.Helper()
		lease, err := budget.ReserveConnection(ctx, connection, capacity-available, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Release)
		return lease
	}
	discover := func(cursor ExpiryCursor) ExpiryPlan {
		t.Helper()
		plan, err := rows.DiscoverExpiryChunk(ctx, db, at, cursor)
		if err != nil || len(plan.rows) != 1 {
			t.Fatalf("discovered %d expired rows: %v", len(plan.rows), err)
		}
		return plan
	}
	first := discover(ExpiryCursor{})
	full := hold(0)
	before := db.head
	cursor, effects, selected, err := rows.ReclaimExpiredChunkChecked(ctx, db, at, first, witness, nil)
	if err != nil || len(effects.Vertices) != 1 || effects.Vertices[0].Key != shortKey ||
		selected != witness || db.CommittedRevision() != before.revision+1 {
		t.Fatalf("ordinary expiry under shared pressure: effects=%d witness=%+v revision=%d err=%v", len(effects.Vertices), selected, db.CommittedRevision(), err)
	}
	full.Release()
	prior := db.head
	plan := discover(cursor)
	verifyCut := func(widePresent bool, deadline time.Time) {
		t.Helper()
		if err := db.WithReadView(func(view *ReadView) error {
			for _, probe := range []struct {
				key     string
				present bool
			}{
				{shortKey, false}, {wideKey, widePresent},
			} {
				_, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, probe.key)
				if err != nil || found != probe.present {
					t.Fatalf("Vertex present=%t, want %t, err=%v", found, probe.present, err)
				}
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, FloorKey[string]{Kind: VertexBarrier, Key: probe.key})
				if err != nil || found == probe.present || found && floor.HLC != stamp {
					t.Fatalf("Vertex barrier = %+v/%t/%v", floor, found, err)
				}
			}
			at, err := VertexExpiryWatermark(ctx, view.Snapshot, view.Generation)
			if err != nil || !at.Equal(deadline) {
				t.Fatalf("expiry watermark = %v/%v, want %v", at, err, deadline)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, trial := range []struct {
		phase     string
		available uint64
	}{
		// One wide Vertex yields three wide edits. Their overlapping sort
		// runs need about 9 MiB, and input and DATA need about 4.5 MiB each.
		{phase: "scratch"},
		{phase: "workspace", available: 17 << 20},
	} {
		t.Run(trial.phase, func(t *testing.T) {
			pressure := hold(trial.available)
			defer pressure.Release()
			charged := budget.Observe().AccountedBytes
			next, effects, selected, err := rows.ReclaimExpiredChunkChecked(ctx, db, at, plan, witness, nil)
			var op, staged *tarp.OpError
			if !errors.Is(err, scratch.ErrVolumeBudget) || !errors.As(err, &op) || op.Outcome != tarp.NotApplied {
				t.Fatalf("configured refusal = %v", err)
			}
			phase := op.Phase
			if errors.As(op.Err, &staged) {
				phase = staged.Phase
			}
			if phase != trial.phase || db.head != prior || db.available() != nil ||
				next.family != cursor.family || next.generation != cursor.generation || !bytes.Equal(next.after, cursor.after) ||
				len(effects.Vertices)+len(effects.Edges)+len(effects.Sources)+len(effects.Floors) != 0 || selected != (TombstoneWitnesses{}) {
				t.Fatalf("refused expiry changed its selected cut or progress: phase=%s revision=%d effects=%d witness=%+v", phase, db.CommittedRevision(), len(effects.Vertices), selected)
			}
			verifyCut(true, firstDue)
			run, volume := db.StorageObservation(), budget.Observe()
			if run.GraphRowRunOpenFiles != 0 || run.GraphRowRunEncodedBytes != 0 || volume.AccountedBytes != charged {
				t.Fatalf("refused expiry retained scratch: run=%+v volume=%+v", run, volume)
			}
		})
	}

	next, effects, selected, err := rows.ReclaimExpiredChunkChecked(ctx, db, at, plan, witness, nil)
	if err != nil || len(effects.Vertices) != 1 || effects.Vertices[0].Key != wideKey || effects.Vertices[0].BarrierAfter != stamp ||
		next.family != plan.next.family || next.generation != plan.next.generation || !bytes.Equal(next.after, plan.next.after) ||
		selected != witness || db.head.active != prior.active || db.head.allocated != prior.allocated || db.head.revision != prior.revision+1 {
		t.Fatalf("retry changed expiry effects or generation: effects=%d witness=%+v head=%+v err=%v", len(effects.Vertices), selected, db.head, err)
	}
	verifyCut(false, at)
	if run, volume := db.StorageObservation(), budget.Observe(); run.GraphRowRunPeakEncodedBytes == 0 ||
		run.GraphRowRunOpenFiles != 0 || run.GraphRowRunEncodedBytes != 0 || volume.AccountedBytes != 0 || volume.Refusals != 2 {
		t.Fatalf("retry failed to spill or release its reservations: run=%+v volume=%+v", run, volume)
	}
}

func TestReclaimExpiredResumesWithFreshCut(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(t.Context(), dir, hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 1)
	expiredDeadline := now.Add(-time.Second)
	old := hlc.Timestamp{WallNs: 11, NodeID: hlc.NodeID{1}}
	renewed := hlc.Timestamp{WallNs: 12, NodeID: hlc.NodeID{1}}
	future := now.Add(time.Hour)
	key := func(i int) string { return fmt.Sprintf("expired:\x00%03d", i) }
	pair := EdgeKey[string]{Tail: "gone", Head: "pair"}
	mixed := EdgeKey[string]{Tail: "mixed", Head: "pair"}
	tombstone := FloorKey[string]{Kind: ContributionTombstone, Tail: mixed.Tail, Head: mixed.Head, ContribID: [24]byte{11}}
	if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		for i := range expiryChunkRows + 3 {
			if err := rows.PutVertex(b, gen, key(i), Vertex[string]{Value: "expired", HLC: old, Expiration: expiredDeadline}); err != nil {
				return err
			}
		}
		for i := range expiryChunkRows + 3 {
			if err := rows.PutSource(b, gen, mixed, SourceID{Ordinal: uint64(i + 1)}, Source{Weight: 2, HLC: old, Expiration: now}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutVertex(b, gen, "permanent", Vertex[string]{Value: "kept"}),
			rows.PutFloor(b, gen, FloorKey[string]{Kind: VertexBarrier, Key: key(0)}, Floor{HLC: renewed}),
			rows.PutFloor(b, gen, tombstone, Floor{HLC: old, Expiration: now}),
			putResetForTest(rows, b, gen, pair, Edge{HLC: old}, Source{Expiration: now}),
			putResetForTest(rows, b, gen, mixed, Edge{HLC: old, LastOrdinal: expiryChunkRows + 4}, Source{Expiration: now}),
			rows.PutSource(b, gen, mixed, SourceID{Ordinal: expiryChunkRows + 4}, Source{Weight: 3}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	pinned, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	cursor, err := reclaimTestChunk(t.Context(), rows, db, now, ExpiryCursor{})
	if err != nil || cursor.after == nil || cursor.family != 0 {
		t.Fatalf("first chunk cursor = %+v, err %v", cursor, err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, s *tarp.Snapshot) error {
		watermark, err := VertexExpiryWatermark(t.Context(), s, gen)
		if err != nil || !watermark.Equal(expiredDeadline) {
			t.Fatalf("first committed expiry watermark = %v, %v", watermark, err)
		}
		if _, found, err := rows.GetVertex(s, gen, key(expiryChunkRows-1)); found || err != nil {
			t.Fatalf("last key in first chunk found=%v err=%v", found, err)
		}
		if _, found, err := rows.GetVertex(s, gen, key(expiryChunkRows)); !found || err != nil {
			t.Fatalf("next chunk key found=%v err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := rows.GetVertex(pinned.Snapshot, pinned.Generation, key(0)); !found || err != nil {
		t.Fatalf("pinned pre-chunk row found=%v err=%v", found, err)
	}
	if watermark, err := VertexExpiryWatermark(t.Context(), pinned.Snapshot, pinned.Generation); err != nil || !watermark.IsZero() {
		t.Fatalf("pinned pre-chunk watermark = %v, %v", watermark, err)
	}
	if err := pinned.Close(); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	stopped, err := reclaimTestChunk(cancelled, rows, db, now, cursor)
	if !errors.Is(err, context.Canceled) || string(stopped.after) != string(cursor.after) {
		t.Fatalf("cancelled chunk advanced cursor = %+v, err %v", stopped, err)
	}
	if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return errors.Join(
			rows.PutVertex(b, gen, key(expiryChunkRows), Vertex[string]{Value: "renewed", Expiration: future, HLC: renewed}),
			rows.PutFloor(b, gen, tombstone, Floor{HLC: renewed, Expiration: future}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExisting(t.Context(), dir, hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	if err := rows.ReclaimExpired(t.Context(), db, now); err != nil {
		t.Fatal(err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, s *tarp.Snapshot) error {
		watermark, err := VertexExpiryWatermark(t.Context(), s, gen)
		if err != nil || !watermark.Equal(expiredDeadline) {
			t.Fatalf("reopened expiry watermark = %v, %v", watermark, err)
		}
		for _, k := range []string{key(0), key(expiryChunkRows + 1), key(expiryChunkRows + 2)} {
			if _, found, err := rows.GetVertex(s, gen, k); found || err != nil {
				t.Fatalf("expired %q found=%v err=%v", k, found, err)
			}
		}
		v, found, err := rows.GetVertex(s, gen, key(expiryChunkRows))
		if err != nil || !found || v.Value != "renewed" {
			t.Fatalf("renewed Vertex = %+v %v %v", v, found, err)
		}
		if _, found, err := rows.GetVertex(s, gen, "permanent"); !found || err != nil {
			t.Fatalf("permanent Vertex found=%v err=%v", found, err)
		}
		for _, test := range []struct {
			floor FloorKey[string]
			clock hlc.Timestamp
		}{
			{FloorKey[string]{Kind: VertexBarrier, Key: key(0)}, renewed},
			{FloorKey[string]{Kind: EdgeBarrier, Tail: pair.Tail, Head: pair.Head}, old},
			{tombstone, renewed},
		} {
			floor, found, err := rows.GetFloor(s, gen, test.floor)
			if err != nil || !found || floor.HLC != test.clock {
				t.Fatalf("floor %+v = %+v %v %v", test.floor, floor, found, err)
			}
		}
		if _, found, err := rows.GetEdge(s, gen, pair); found || err != nil {
			t.Fatalf("dead Edge found=%v err=%v", found, err)
		}
		edge, found, err := rows.GetEdge(s, gen, mixed)
		if err != nil || !found || edge.HLC != old || edge.LastOrdinal != expiryChunkRows+4 {
			t.Fatalf("mixed Edge = %+v %v %v", edge, found, err)
		}
		count := 0
		for source, err := range rows.Sources(t.Context(), s, gen, mixed) {
			if err != nil || source.ID.Ordinal != edge.LastOrdinal || source.Source.Weight != 3 {
				t.Fatalf("mixed Source = %+v %v", source, err)
			}
			count++
		}
		if count != 1 {
			t.Fatalf("mixed bucket retained %d Sources", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	revision := db.head.revision
	if err := rows.ReclaimExpired(t.Context(), db, now); err != nil || db.head.revision != revision {
		t.Fatalf("repeated reclaim changed revision %d to %d, err %v", revision, db.head.revision, err)
	}
}

func TestReclaimExpiredRestartsOnGenerationChange(t *testing.T) {
	db, err := Open(t.Context(), t.TempDir(), hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(2000, 0)
	if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		for i := range expiryChunkRows + 1 {
			key := fmt.Sprintf("old-%03d", i)
			if err := rows.PutVertex(b, gen, key, Vertex[string]{Expiration: now}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cursor, err := reclaimTestChunk(t.Context(), rows, db, now, ExpiryCursor{})
	if err != nil || cursor.after == nil {
		t.Fatalf("initial cursor = %+v, err %v", cursor, err)
	}
	stale, err := rows.DiscoverExpiryChunk(t.Context(), db, now, cursor)
	if err != nil || !stale.Pending() {
		t.Fatalf("old generation has no pending expiry row: %+v, err %v", stale, err)
	}
	next, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer next.Abort()
	if err := next.Apply(func(gen uint64, b Writer) error {
		return rows.PutVertex(b, gen, "earlier-key", Vertex[string]{Expiration: now})
	}); err != nil {
		t.Fatal(err)
	}
	if err := next.Publish(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	restarted, effects, err := rows.ReclaimExpiredChunk(t.Context(), db, now, stale)
	if err != nil || restarted.generation != next.ID() || restarted.after != nil || len(effects.Vertices) != 0 {
		t.Fatalf("stale plan reset = %+v, effects %+v, err %v", restarted, effects, err)
	}
	resumed, err := reclaimTestChunk(t.Context(), rows, db, now, restarted)
	if err != nil || resumed.generation != next.ID() {
		t.Fatalf("resumed cursor = %+v, err %v", resumed, err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, s *tarp.Snapshot) error {
		if _, found, err := rows.GetVertex(s, gen, "earlier-key"); found || err != nil {
			t.Fatalf("new generation earlier key found=%v err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func reclaimTestChunk(ctx context.Context, rows *Rows[string, string], db *DB, now time.Time, cursor ExpiryCursor) (ExpiryCursor, error) {
	plan, err := rows.DiscoverExpiryChunk(ctx, db, now, cursor)
	if err != nil {
		return cursor, err
	}
	next, _, err := rows.ReclaimExpiredChunk(ctx, db, now, plan)
	return next, err
}

func TestReclaimExpiredChunkRefusesInvalidWriterPreimage(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(3000, 0).UTC()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return errors.Join(
			rows.PutVertex(b, gen, "a", Vertex[string]{Value: "first", Expiration: at}),
			rows.PutVertex(b, gen, "b", Vertex[string]{Value: "second", Expiration: at}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	plan, err := rows.DiscoverExpiryChunk(ctx, db, at, ExpiryCursor{})
	if err != nil || len(plan.rows) != 2 {
		t.Fatalf("two due Vertices not discovered: %d/%v", len(plan.rows), err)
	}
	target := plan.rows[1]
	invalid := bytes.Repeat([]byte("not a Vertex header"), 4096)
	if err := db.raw.Put(target.Key, invalid); err != nil {
		t.Fatal(err)
	}
	restore := corruptDATAValue(t, dir, invalid)
	next, effects, err := rows.ReclaimExpiredChunk(ctx, db, at, plan)
	if !errors.Is(err, ErrInvalidRow) || next.Generation() != plan.start.Generation() ||
		len(effects.Vertices) != 0 || db.CommittedRevision() != old.Revision {
		t.Fatalf("writer accepted a malformed replacement or changed the cut: next=%+v effects=%+v revision=%d err=%v",
			next, effects, db.CommittedRevision(), err)
	}
	restore()
	if err := db.raw.Put(target.Key, target.Value); err != nil {
		t.Fatal(err)
	}
	next, effects, err = rows.ReclaimExpiredChunk(ctx, db, at, plan)
	if err != nil || next.Generation() != old.Generation || len(effects.Vertices) != 2 || db.CommittedRevision() != old.Revision+1 {
		t.Fatalf("corrected attempt = %+v/%+v/revision %d/%v", next, effects, db.CommittedRevision(), err)
	}
	for _, row := range []struct{ key, value string }{{"a", "first"}, {"b", "second"}} {
		if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, row.key); err != nil || !found || got.Value != row.value {
			t.Fatalf("old pin Vertex %q = %q/%t/%v, want %q", row.key, got.Value, found, err, row.value)
		}
	}
}

func TestReclaimExpiredChunkRevalidatesSelectedRows(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(3000, 0).UTC()
	future := now.Add(time.Hour)
	old := hlc.Timestamp{WallNs: 1, NodeID: hlc.NodeID{1}}
	newer := hlc.Timestamp{WallNs: 2, NodeID: hlc.NodeID{1}}
	source := Source{Weight: 1, Expiration: now, HLC: old}
	renewed := Source{Weight: 2, Expiration: future, HLC: newer}
	replaced := Source{Weight: 3, Expiration: now, HLC: newer}
	mixed := EdgeKey[string]{Tail: "a", Head: "b"}
	gone := EdgeKey[string]{Tail: "a", Head: "c"}
	grew := EdgeKey[string]{Tail: "a", Head: "d"}
	id := func(n byte) SourceID { return SourceID{ContribID: [24]byte{n}} }
	removeID, renewID, replaceID := id(1), id(2), id(3)
	floor := FloorKey[string]{Kind: ContributionTombstone, Tail: mixed.Tail, Head: mixed.Head, ContribID: [24]byte{4}}
	renewFloor := floor
	renewFloor.ContribID = [24]byte{5}
	update := func(f func(uint64, Writer) error) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error { return f(gen, b) }); err != nil {
			t.Fatal(err)
		}
	}
	update(func(gen uint64, b Writer) error {
		return errors.Join(
			rows.PutVertex(b, gen, "expired", Vertex[string]{Value: "expired", Expiration: now, HLC: old}),
			rows.PutVertex(b, gen, "renewed", Vertex[string]{Value: "old", Expiration: now, HLC: old}),
			putResetForTest(rows, b, gen, mixed, Edge{HLC: old}, source),
			putResetForTest(rows, b, gen, gone, Edge{HLC: old, LastOrdinal: 17}, source),
			rows.PutEdge(b, gen, grew, Edge{HLC: old}),
			rows.ReplaceSource(b, gen, mixed, removeID, nil, &source),
			rows.ReplaceSource(b, gen, mixed, renewID, nil, &source),
			rows.ReplaceSource(b, gen, mixed, replaceID, nil, &source),
			rows.PutFloor(b, gen, floor, Floor{HLC: old, Expiration: now}),
			rows.PutFloor(b, gen, renewFloor, Floor{HLC: old, Expiration: now}),
			rows.MarkIncomingEdgeIndex(b, gen),
			rows.MarkSourceOrder(b, gen),
		)
	})
	discover := func(cursor ExpiryCursor) ExpiryPlan {
		t.Helper()
		plan, err := rows.DiscoverExpiryChunk(ctx, db, now, cursor)
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	apply := func(plan ExpiryPlan) (ExpiryCursor, ExpiryEffects[string]) {
		t.Helper()
		next, effects, err := rows.ReclaimExpiredChunk(ctx, db, now, plan)
		if err != nil {
			t.Fatal(err)
		}
		return next, effects
	}

	vertexPlan := discover(ExpiryCursor{})
	if !vertexPlan.Pending() || vertexPlan.Next().Generation() != 0 {
		t.Fatalf("Vertex plan can advance without a commit: %+v", vertexPlan.Next())
	}
	revision := db.head.revision
	if _, effects, err := rows.ReclaimExpiredChunk(ctx, db, now.Add(-time.Nanosecond), vertexPlan); err != nil ||
		len(effects.Vertices) != 0 || db.head.revision != revision {
		t.Fatalf("rolled-back clock reclaimed a live row: %+v %v", effects, err)
	}
	update(func(gen uint64, b Writer) error {
		return rows.PutVertex(b, gen, "renewed", Vertex[string]{Value: "new", Expiration: future, HLC: newer})
	})
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	stopped, rejected, err := rows.ReclaimExpiredChunk(cancelled, db, now, vertexPlan)
	if !errors.Is(err, context.Canceled) || stopped.Generation() != 0 || len(rejected.Vertices) != 0 {
		t.Fatalf("cancelled plan advanced or emitted effects: %+v %+v %v", stopped, rejected, err)
	}
	cursor, effects := apply(vertexPlan)
	if len(effects.Vertices) != 1 || effects.Vertices[0].Key != "expired" || effects.Vertices[0].Metadata.HLC != old {
		t.Fatalf("Vertex effects = %+v", effects)
	}

	sourcePlan := discover(cursor)
	if !sourcePlan.Pending() || sourcePlan.ScannedSources() != 5 {
		t.Fatalf("Source discovery did not measure five rows: %+v", sourcePlan)
	}
	update(func(gen uint64, b Writer) error {
		return errors.Join(
			rows.ReplaceSource(b, gen, mixed, renewID, &source, &renewed),
			rows.ReplaceSource(b, gen, mixed, replaceID, &source, &replaced),
		)
	})
	cursor, effects = apply(sourcePlan)
	if len(effects.Sources) != 3 || effects.Sources[0] != (SourceExpiry[string]{mixed, SourceEntry{Source: source}}) ||
		effects.Sources[1] != (SourceExpiry[string]{mixed, SourceEntry{ID: removeID, Source: source}}) ||
		effects.Sources[2] != (SourceExpiry[string]{gone, SourceEntry{Source: source}}) {
		t.Fatalf("Source effects = %+v", effects)
	}

	edgePlan := discover(cursor)
	if !edgePlan.Pending() || edgePlan.ScannedEdges() != 3 {
		t.Fatalf("Edge discovery did not measure three rows: %+v", edgePlan)
	}
	update(func(gen uint64, b Writer) error {
		return rows.ReplaceSource(b, gen, grew, id(8), nil, &renewed)
	})
	reject := errors.New("applied Edge no longer owns the preimage")
	revision = db.head.revision
	next, refused, _, err := rows.ReclaimExpiredChunkChecked(ctx, db, now, edgePlan, TombstoneWitnesses{}, func(gen uint64, snap *tarp.Snapshot, effects ExpiryEffects[string]) error {
		if current, found, err := rows.GetSource(snap, gen, grew, id(8)); err != nil || !found || !current.Equal(renewed) {
			t.Fatalf("writer snapshot lost the renewed Source: %+v/%t/%v", current, found, err)
		}
		if _, found, err := rows.GetEdge(snap, gen, gone); err != nil || !found {
			t.Fatalf("writer snapshot did not precede its own staged removal: %t/%v", found, err)
		}
		if len(effects.Edges) != 1 || effects.Edges[0].Key != gone || effects.Edges[0].BarrierBefore != (hlc.Timestamp{}) || effects.Edges[0].BarrierAfter != old {
			t.Fatalf("writer candidate did not carry the exact Edge preimage: %+v", effects)
		}
		return reject
	})
	if !errors.Is(err, reject) || len(refused.Edges) != 0 || db.head.revision != revision || next.family != cursor.family {
		t.Fatalf("refused Edge expiry advanced the writer or cursor: %+v %+v %v", next, refused, err)
	}
	cursor, effects = apply(edgePlan)
	if len(effects.Edges) != 1 || effects.Edges[0].Key != gone || effects.Edges[0].Before.LastOrdinal != 17 ||
		effects.Edges[0].BarrierBefore != (hlc.Timestamp{}) || effects.Edges[0].BarrierAfter != old {
		t.Fatalf("Edge effects = %+v", effects)
	}
	for range 2 { // No Vertex or Edge tombstones in this fixture.
		plan := discover(cursor)
		if plan.Pending() {
			t.Fatal("unexpected tombstone before contribution family")
		}
		cursor = plan.Next()
	}
	floorPlan := discover(cursor)
	update(func(gen uint64, b Writer) error {
		return rows.PutFloor(b, gen, renewFloor, Floor{HLC: newer, Expiration: future})
	})
	cursor, effects = apply(floorPlan)
	if !cursor.Done() || len(effects.Floors) != 1 || effects.Floors[0].Key != floor ||
		effects.Floors[0].Floor.HLC != old {
		t.Fatalf("tombstone progress/effects: %+v %+v", cursor, effects)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		vertex, found, err := rows.GetVertex(snap, gen, "renewed")
		if err != nil || !found || vertex.Value != "new" {
			t.Fatalf("renewed Vertex = %+v %t %v", vertex, found, err)
		}
		edge, found, err := rows.GetEdge(snap, gen, mixed)
		if err != nil || !found || edge.HLC != old {
			t.Fatalf("mixed Edge = %+v %t %v", edge, found, err)
		}
		for key, want := range map[EdgeKey[string]]bool{gone: false, grew: true} {
			_, found, err := rows.GetEdge(snap, gen, key)
			if err != nil || found != want {
				t.Fatalf("Edge %+v found=%t err=%v", key, found, err)
			}
		}
		for k, ts := range map[FloorKey[string]]hlc.Timestamp{
			{Kind: VertexBarrier, Key: "expired"}:                 old,
			{Kind: EdgeBarrier, Tail: gone.Tail, Head: gone.Head}: old,
			renewFloor: newer,
		} {
			f, found, err := rows.GetFloor(snap, gen, k)
			if err != nil || !found || f.HLC != ts {
				t.Fatalf("Floor %+v = %+v %t %v", k, f, found, err)
			}
		}
		for id, want := range map[SourceID]Source{renewID: renewed, replaceID: replaced} {
			actual, found, err := rows.GetSource(snap, gen, mixed, id)
			if err != nil || !found || actual != want {
				t.Fatalf("Source %+v = %+v %t %v", id, actual, found, err)
			}
		}
		summary, err := rows.SummarizeEdgeSources(ctx, snap, gen, mixed, edge, now, nil)
		if err != nil || summary.Retained.Count != 2 || summary.Count != 1 || summary.Weight != renewed.Weight {
			t.Fatalf("remaining ordered Sources = %+v %v", summary, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGenerationInheritVertexExpiryWatermark(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	first := time.Unix(123, 456)
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		return StageVertexExpiryWatermark(ctx, snap, w, gen, first)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	check := func(want time.Time) {
		t.Helper()
		if err := target.Inspect(ctx, func(active, hidden GenerationRows) error {
			for cut, expected := range map[GenerationRows]time.Time{active: first, hidden: want} {
				got, err := VertexExpiryWatermark(ctx, cut.snapshot, cut.ID())
				if err != nil || !got.Equal(expected) {
					t.Fatalf("generation %d expiry watermark = %v/%v, want %v", cut.ID(), got, err, expected)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(time.Time{})
	if err := target.InheritVertexExpiryWatermark(ctx); err != nil {
		t.Fatal(err)
	}
	check(first)
	later := first.Add(time.Nanosecond)
	if err := target.Inspect(ctx, func(_, hidden GenerationRows) error {
		return target.Apply(func(gen uint64, w Writer) error {
			return StageVertexExpiryWatermark(ctx, hidden.snapshot, w, gen, later)
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.InheritVertexExpiryWatermark(ctx); err != nil {
		t.Fatal(err)
	}
	check(later)
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := VertexExpiryWatermark(ctx, old.Snapshot, old.Generation); err != nil || !got.Equal(first) {
		t.Fatalf("old pin watermark = %v/%v, want %v", got, err, first)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		got, err := VertexExpiryWatermark(ctx, snap, gen)
		if err != nil || !got.Equal(later) {
			t.Fatalf("selected watermark = %v/%v, want %v", got, err, later)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReclaimExpiredVertexTombstoneUsesTheWriterClockPreimage(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(4000, 0).UTC()
	deadline := now.Add(time.Hour)
	old := hlc.Timestamp{WallNs: 1}
	clock := hlc.Timestamp{WallNs: 2}
	retained := FloorKey[string]{Kind: VertexTombstone, Key: "retained"}
	clockless := FloorKey[string]{Kind: VertexTombstone, Key: "clockless"}
	barrier := FloorKey[string]{Kind: VertexTombstone, Key: "barrier"}
	renewed := FloorKey[string]{Kind: VertexTombstone, Key: "renewed"}
	tombstone := Floor{HLC: old, Expiration: now}
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return errors.Join(
			rows.PutVertex(b, gen, retained.Key, Vertex[string]{Value: "old", Expiration: deadline}),
			rows.PutVertex(b, gen, clockless.Key, Vertex[string]{Value: "clockless", Expiration: deadline}),
			rows.PutFloor(b, gen, retained, tombstone),
			rows.PutFloor(b, gen, clockless, tombstone),
			rows.PutFloor(b, gen, barrier, tombstone),
			rows.PutFloor(b, gen, renewed, tombstone),
		)
	})
	if err != nil {
		t.Fatal(err)
	}
	var cursor ExpiryCursor
	var plan ExpiryPlan
	for !cursor.Done() {
		plan, err = rows.DiscoverExpiryChunk(ctx, db, now, cursor)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Pending() {
			break
		}
		cursor = plan.Next()
	}
	if !plan.Pending() || plan.family != byte(VertexTombstone) {
		t.Fatalf("no Vertex tombstone expiry plan: %+v", plan)
	}
	// Discovery saw no retained clock. The same D4 can coexist with an
	// authoritative HLC by the time its exact removal commits.
	err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		return errors.Join(
			rows.PutVertex(b, gen, retained.Key, Vertex[string]{Value: "new", Expiration: deadline, HLC: clock}),
			rows.PutFloor(b, gen, FloorKey[string]{Kind: VertexBarrier, Key: barrier.Key}, Floor{HLC: clock}),
			rows.PutFloor(b, gen, renewed, Floor{HLC: clock, Expiration: deadline}),
		)
	})
	if err != nil {
		t.Fatal(err)
	}
	revision := db.head.revision
	if _, effects, err := rows.ReclaimExpiredChunk(ctx, db, now.Add(-time.Nanosecond), plan); err != nil ||
		len(effects.Floors) != 0 || db.head.revision != revision {
		t.Fatalf("clock rollback changed the floor cut: %+v/%v", effects, err)
	}
	_, effects, err := rows.ReclaimExpiredChunk(ctx, db, now, plan)
	if err != nil || len(effects.Floors) != 3 {
		t.Fatalf("committed Vertex tombstone effects = %+v/%v", effects, err)
	}
	for _, effect := range effects.Floors {
		if effect.Floor != tombstone ||
			(effect.Key != retained && effect.Key != clockless && effect.Key != barrier) ||
			effect.RetainedVertexClock != (effect.Key == retained) || effect.RetainedVertexBarrier != (effect.Key == barrier) {
			t.Fatalf("expired floor did not use the same writer's Vertex preimage: %+v", effect)
		}
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, key := range []FloorKey[string]{retained, clockless, barrier, renewed} {
			got, found, err := rows.GetFloor(snap, gen, key)
			if err != nil || found != (key == renewed) || found && got != (Floor{HLC: clock, Expiration: deadline}) {
				t.Fatalf("post-commit floor for %v = %+v/%t/%v", key, got, found, err)
			}
		}
		metadata, found, err := rows.GetVertexMetadata(snap, gen, retained.Key)
		if err != nil || !found || metadata.HLC != clock || !metadata.Expiration.Equal(deadline) {
			t.Fatalf("kept Vertex metadata = %+v/%t/%v", metadata, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
