package storedquery

import (
	"errors"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graph/traversal"
	"github.com/anaregdesign/lantern/core/graphcache/internal/queryscope"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredTraversalStorageBytesDoNotConsumeRemainingRows(t *testing.T) {
	reader := NewTraversal[struct{}](nil, nil, time.Time{}, nil, traversal.PPRWorkBudget{MaxTouchedEdges: 2})
	if err := reader.chargeStorageRow(maxStoredTraversalReadBytes); err != nil {
		t.Fatal(err)
	}
	err := reader.chargeStorageRow(1)
	var exhaustion *storedTraversalBudgetError
	if !errors.Is(err, ErrStoredTraversalBudgetExceeded) || !errors.As(err, &exhaustion) ||
		exhaustion.resource != storedTraversalBytes || exhaustion.limit != maxStoredTraversalReadBytes {
		t.Fatalf("expected byte budget error, got %v", err)
	}
	if reader.storageRows != 1 || reader.storageBytes != maxStoredTraversalReadBytes {
		t.Fatalf("rejected row charged counters: rows=%d bytes=%d", reader.storageRows, reader.storageBytes)
	}
}

func TestStoredTraversalAdmitsAdjacencyBeforeDecodingAndChargesOnce(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	pair := graphstore.EdgeKey[string]{Tail: "tail\x00", Head: "head\x00\x00"}
	long := strings.Repeat("x", 32)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.PutEdge(writer, gen, pair, graphstore.Edge{})
	}); err != nil {
		t.Fatal(err)
	}
	// Raw fixture edits exercise traversal admission on malformed physical keys.
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, writer *tarp.WriteBatch) error {
		for i, edge := range []graphstore.EdgeKey[string]{{Tail: "invalid-out", Head: long}, {Tail: long, Head: "invalid-in"}} {
			var keys edgeKeyFixture
			if err := rows.PutEdge(&keys, gen, edge, graphstore.Edge{}); err != nil {
				return err
			}
			// PutEdge emits the primary followed by the incoming projection.
			// Keep the chosen range prefix and truncate its second terminator.
			key := keys[i]
			writer.Put(key[:len(key)-1], nil)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	all := []queryscope.KeyRange{{}}
	point := func(key string) queryscope.KeyRange { return queryscope.KeyRange{Lower: key, Upper: key + "\x00"} }
	scope, err := queryscope.NewViewWithEdgeFilters(all, all, []queryscope.EdgeRangeFilter{{
		Endpoints: all,
		Excluded:  []queryscope.KeyPairRange{{Tail: point(pair.Tail), Head: point(pair.Head)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })
	for _, tc := range []struct {
		name, good, bad string
		scan            func(*Traversal[string], string) iter.Seq2[graphstore.FoldedEdge[string], error]
	}{
		{"outgoing", pair.Tail, "invalid-out", func(reader *Traversal[string], tail string) iter.Seq2[graphstore.FoldedEdge[string], error] {
			return reader.outgoing(ctx, tail, "")
		}},
		{"incoming", pair.Head, "invalid-in", func(reader *Traversal[string], head string) iter.Seq2[graphstore.FoldedEdge[string], error] {
			return reader.incoming(ctx, head)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(reader *Traversal[string], endpoint string) error {
				for edge, err := range tc.scan(reader, endpoint) {
					if err == nil {
						t.Fatalf("scan returned a denied or malformed Edge: %+v", edge)
					}
					return err
				}
				return nil
			}
			walk := func(remaining int) *Traversal[string] {
				reader := NewTraversal(rows, view, time.Time{}, scope, traversal.PPRWorkBudget{MaxTouchedEdges: 1})
				reader.storageBytes = maxStoredTraversalReadBytes - remaining
				return reader
			}
			logical := len(pair.Tail) + len(pair.Head)
			reader := walk(logical)
			if err := read(reader, tc.good); err != nil || reader.storageRows != 1 || reader.storageBytes != maxStoredTraversalReadBytes {
				t.Fatalf("escaped denied pair charged %d rows/%d bytes, %v", reader.storageRows, reader.storageBytes, err)
			}
			reader = walk(logical - 1)
			if err := read(reader, tc.good); !errors.Is(err, ErrStoredTraversalBudgetExceeded) || reader.storageRows != 0 || reader.storageBytes != maxStoredTraversalReadBytes-logical+1 {
				t.Fatalf("inexact width accepted a pair beyond the logical budget: %d rows/%d bytes, %v", reader.storageRows, reader.storageBytes, err)
			}
			reader = walk(1)
			if err := read(reader, tc.bad); !errors.Is(err, ErrStoredTraversalBudgetExceeded) || reader.storageRows != 0 {
				t.Fatalf("malformed key decoded beyond the byte budget: %d rows, %v", reader.storageRows, err)
			}
			reader = walk(maxStoredTraversalReadBytes)
			reader.storageRows = reader.maxStorageRows
			if err := read(reader, tc.bad); !errors.Is(err, ErrStoredTraversalBudgetExceeded) || reader.storageRows != 1 || reader.storageBytes != 0 {
				t.Fatalf("malformed key decoded beyond the row budget: %d rows/%d bytes, %v", reader.storageRows, reader.storageBytes, err)
			}
			reader = walk(maxStoredTraversalReadBytes)
			if err := read(reader, tc.bad); !errors.Is(err, graphstore.ErrInvalidRow) || reader.storageRows != 0 {
				t.Fatalf("admitted malformed key = %d rows, %v", reader.storageRows, err)
			}
		})
	}
}

type edgeKeyFixture [][]byte

func (f *edgeKeyFixture) Put(key, _ []byte) { *f = append(*f, key) }
func (*edgeKeyFixture) Delete([]byte)       { panic("unexpected Edge deletion") }

func TestStoredTraversalVertexMaterializationKeepsOnlyLiveOwnedReads(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(writer, gen, "old", graphstore.Vertex[string]{Value: "elapsed", Expiration: now.Add(-time.Second)}),
			rows.PutVertex(writer, gen, "new", graphstore.Vertex[string]{Value: "live", Expiration: now.Add(time.Second)}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		var reserved, retained []uint64
		reserve := func(bytes uint64) error {
			reserved = append(reserved, bytes)
			return nil
		}
		retain := func(bytes uint64) { retained = append(retained, bytes) }
		walk := NewTraversal(rows, view, now, nil, traversal.PPRWorkBudget{})
		walk.WithVertexMaterialization(reserve, retain)
		if value, found, err := walk.vertex("old"); value != "" || found || err != nil || len(reserved) != 1 || reserved[0] <= uint64(len("elapsed")) || len(retained) != 0 {
			t.Fatalf("elapsed body reservation/ownership = %q/%t/%v, reserved %v, retained %v", value, found, err, reserved, retained)
		}
		if value, found, err := walk.vertex("new"); value != "live" || !found || err != nil || len(reserved) != 2 || len(retained) != 1 || retained[0] != reserved[1] {
			t.Fatalf("live body reservation/ownership = %q/%t/%v, reserved %v, retained %v", value, found, err, reserved, retained)
		}
		reserved, retained = nil, nil
		limited := NewTraversal(rows, view, now, nil, traversal.PPRWorkBudget{MaxTouchedEdges: 1})
		limited.WithVertexMaterialization(reserve, retain)
		if _, _, err := limited.vertex("old"); err != nil {
			return err
		}
		if value, found, err := limited.vertex("new"); value != "" || found || !errors.Is(err, ErrStoredTraversalBudgetExceeded) || len(reserved) != 1 || len(retained) != 0 {
			t.Fatalf("transport allowance displaced the storage row limit: %q/%t/%v, reserved %v, retained %v", value, found, err, reserved, retained)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
