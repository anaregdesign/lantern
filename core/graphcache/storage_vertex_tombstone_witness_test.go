package graphcache

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestDurableVertexTombstoneMinimumAndCapacityFollowAppliedOverlay(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0).UTC()
	first, second := now.Add(time.Minute), now.Add(2*time.Minute)
	successor := "second-" + strings.Repeat("\x00", 1<<19)
	stamp := hlc.Timestamp{WallNs: 1}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "first"}, graphstore.Floor{HLC: stamp, Expiration: first}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: successor}, graphstore.Floor{HLC: stamp, Expiration: second}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return c.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	c.SetCausalMetadataLimits(CausalMetadataLimits{MaxVertexEntries: 2})
	now = first
	if tx, err := c.BeginVertexPutContext(ctx, []VertexItem[string, string]{{Key: "new", Value: "new"}}, hlc.Timestamp{WallNs: 2}, false, nil); err == nil {
		tx.Abort()
		t.Fatal("elapsed but unreclaimed D4 did not retain its capacity slot")
	} else {
		var limit *CausalMetadataCapacityError
		if !errors.As(err, &limit) || limit.Current != 2 || limit.Requested != 1 {
			t.Fatalf("D4 capacity rejection = %v", err)
		}
	}

	initial := c.CausalMetadataStats()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	var nextStamp = hlc.Timestamp{WallNs: 3}
	items := []VertexItem[string, string]{{Key: "first", Value: "restored"}}
	stage := func() *VertexPutTransaction[string, string] {
		t.Helper()
		tx, err := c.BeginVertexPutContext(ctx, items, nextStamp, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !c.durableVertexTombstones.oldest.Equal(second) || c.durableVertexTombstones.count != 1 ||
			c.vertexTombstoneDeadlines.entries != nil || c.vertexTombstoneDeadlines.positions != nil {
			tx.Abort()
			t.Fatal("the pending clear did not mask the durable minimum")
		}
		return tx
	}
	keys := StorageKeys[string]{Vertices: []string{"first"}}
	expected := c.AppliedVertexTombstoneWitness()
	write := func(tx *VertexPutTransaction[string, string], reject error) (graphstore.VertexTombstoneWitness, error) {
		return db.UpdateRowsWithVertexTombstoneWitness(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := tx.StoreRows(ctx, rows, snap, w, g, keys); err != nil {
				return err
			}
			return reject
		}, nil, expected)
	}
	tx := stage()
	refused := &tarp.OpError{Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
	_, err = write(tx, refused)
	tx.Abort()
	if got := c.CausalMetadataStats(); !errors.Is(err, refused) || got != initial || !got.OldestVertexRetentionDeadline.Equal(first) ||
		db.CommittedRevision() != old.Revision || c.AppliedVertexTombstoneWitness() != expected || c.StorageError() != nil {
		t.Fatalf("refused write changed the applied cut: %+v -> %+v, %v", initial, got, err)
	}
	tx = stage()
	defer tx.Abort()
	published, err := write(tx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx.StorageVerticesPublished(keys)
	if err := c.StorageVertexTombstonesPublished(expected, published); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	stats := c.CausalMetadataStats()
	if stats.VertexEntries != 2 || !stats.OldestVertexRetentionDeadline.Equal(second) || len(c.vertexTombstoneEdits) != 0 {
		t.Fatalf("committed Put changed the D4 overlay accounting: %+v", stats)
	}
	if oldest, certified, err := old.Rows().OldestVertexTombstoneDeadline(ctx); err != nil || !certified || !oldest.Equal(first) {
		t.Fatalf("old cut lost its unmasked minimum: %v/%t/%v", oldest, certified, err)
	}
	if err := errors.Join(old.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	if got := c.CausalMetadataStats(); got != stats {
		t.Fatalf("sampling Stats accessed the closed database: %+v -> %+v", stats, got)
	}
	empty := func(func(graphstore.FloorEntry[string], error) bool) {}
	if match, err := c.MatchesUniqueReplicationTombstones(ctx, empty); match || err == nil {
		t.Fatalf("unreadable D4 rows proved an empty Snapshot: %t/%v", match, err)
	}
}
