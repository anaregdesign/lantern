package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestSnapshotEdgeRemovalPublishesOnlyAfterSelector(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	floorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
	source := graphstore.Source{HLC: hlc.Timestamp{WallNs: 1}, Weight: 7}
	tombstone := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 2}, Expiration: at.Add(time.Hour)}
	seed := func(gen uint64, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Value: "head"}),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(seed(gen, w), rows.PutEdge(w, gen, key, graphstore.Edge{HLC: source.HLC}),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{}, nil, &source))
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
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	live := NewGraphCacheWithStaging[string, string](0)
	if err := live.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	bucket := live.edges.bucket(key.Tail, key.Head)
	beforeStats := live.CausalMetadataStats()
	if bucket == nil || beforeStats.EdgeEntries != 1 {
		t.Fatalf("initial Edge bucket or causal identity missing: %v/%+v", bucket != nil, beforeStats)
	}
	config := live.NewStorageSnapshotCandidate()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		return errors.Join(seed(gen, w), rows.PutFloor(w, gen, floorKey, tombstone))
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	var base *ColdVertexSnapshotBase
	var removal *graphstore.SnapshotEdgeRemoval[string]
	if err := target.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		edits, err := rows.CompareSnapshotGraphEdits(ctx, active.Rows(), staged, at)
		if err != nil || edits == nil || edits.Removal == nil {
			t.Fatalf("missing terminal Edge removal: %v/%v", edits, err)
		}
		removal = edits.Removal
		base, err = live.CertifyColdVertexSnapshotBase(ctx, rows, active)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	begin := func() *WholeStateInstall[string, string] {
		t.Helper()
		stage, err := live.BeginSnapshotEdgeRemovalStorageGenerationInstall(ctx, config, base, removal)
		if err != nil {
			t.Fatal(err)
		}
		return stage
	}
	unselected := func() {
		t.Helper()
		if live.edges.bucket(key.Tail, key.Head) != bucket || live.edgeHasFloorsLocked(EdgeKey[string](key)) {
			t.Fatal("unselected proof mutated the original projection")
		}
	}
	rejected := errors.New("test selector refusal")
	stage := begin()
	defer stage.Abort()
	err = target.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error {
		unselected()
		return rejected
	})
	stage.Abort()
	if !errors.Is(err, rejected) || live.CausalMetadataStats() != beforeStats {
		t.Fatalf("abort changed original causal state: %v", err)
	}
	unselected()

	stage = begin()
	defer stage.Abort()
	if err := target.Publish(ctx, func(_, staged uint64, snap *tarp.Snapshot) error {
		return rows.VerifySnapshotEdgeRemoval(ctx, snap, staged, removal)
	}); err != nil {
		t.Fatal(err)
	}
	stage.CommitStorageGeneration()
	if live.edges.bucket(key.Tail, key.Head) != nil || live.VertexCount() != 2 {
		t.Fatal("selected removal did not leave both endpoints without an Edge")
	}
	stats := live.CausalMetadataStats()
	deadlineBytes := causalEdgeDeadlineEntryBaseBytes + causalKeyPayloadBytes(key.Tail) + causalKeyPayloadBytes(key.Head)
	if stats.EdgeEntries != beforeStats.EdgeEntries || stats.EdgeEstimatedBytes != beforeStats.EdgeEstimatedBytes+deadlineBytes ||
		!stats.OldestEdgeRetentionDeadline.Equal(tombstone.Expiration) {
		t.Fatalf("selected tombstone did not take over the causal identity: %+v", stats)
	}
	value, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{})
	if err != nil || !found || !value.Equal(source) {
		t.Fatalf("selected deletion changed old pinned Source: %+v/%t/%v", value, found, err)
	}
}
