package graphcache

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/tarp"
)

type storedEdgePutEndpointFixture struct {
	cache *GraphCache[string, string]
	db    *graphstore.DB
	rows  *graphstore.Rows[string, string]
}

func newStoredEdgePutEndpointFixture(t *testing.T, clock func() time.Time, ramSearch bool, vertices map[string]graphstore.Vertex[string]) storedEdgePutEndpointFixture {
	t.Helper()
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
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		for key, vertex := range vertices {
			if err := rows.PutVertex(writer, gen, key, vertex); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(writer, gen)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = clock
	c.RetainDanglingEdgeHistory()
	if err := c.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreReceiptStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.CertifyStorageVertexTombstones(ctx), c.CertifyStorageEdgeTombstones(ctx), c.CertifyStorageContributionTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if ramSearch {
		c.EnableSearchIndex(func(_ string, value string) search.Document { return search.Text(value) }, strings.Compare)
	}
	return storedEdgePutEndpointFixture{cache: c, db: db, rows: rows}
}

func (f storedEdgePutEndpointFixture) begin(t *testing.T, items ...EdgeItem[string]) *EdgeResetTransaction[string, string] {
	t.Helper()
	tx, err := f.cache.BeginStoredLocalEdgePuts(t.Context(), items, hlc.Timestamp{WallNs: 2}, nil)
	if err != nil || tx == nil || len(tx.owners) == 0 || tx.owners[0].putEndpoints == nil {
		tx.Abort()
		t.Fatalf("prepare Edge Put with endpoint proof = %v/%v", tx, err)
	}
	t.Cleanup(tx.Abort)
	return tx
}

func (f storedEdgePutEndpointFixture) write(t *testing.T, writer StorageRowWriter[string, string], refuse error) (graphstore.TombstoneWitnesses, error) {
	t.Helper()
	ctx := t.Context()
	return f.db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := writer.StoreRows(ctx, f.rows, snap, w, gen, StorageKeys[string]{}); err != nil {
			return err
		}
		return refuse
	}, nil, f.cache.AppliedTombstoneWitnesses())
}

func (f storedEdgePutEndpointFixture) update(t *testing.T, apply func(uint64, graphstore.Writer) error) {
	t.Helper()
	if err := f.db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return apply(gen, w)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoredEdgePutEndpointPromotesAndRevivesOnlyAfterSelection(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	stamp := hlc.Timestamp{WallNs: 1}
	isolate := graphstore.Vertex[string]{Value: "keep the isolated payload", HLC: stamp}
	prior := graphstore.Vertex[string]{Value: "discard the expired payload", HLC: stamp, Expiration: now.Add(time.Minute)}
	f := newStoredEdgePutEndpointFixture(t, func() time.Time { return now }, false, map[string]graphstore.Vertex[string]{
		"isolated": isolate, "renew": prior,
	})
	if f.cache.UsesSettledUnprojectedEdgeHeaders() || f.cache.appliedVertexSlotLocked("isolated").kind != appliedVertexMissing ||
		f.cache.appliedVertexSlotLocked("renew").kind != appliedVertexMissing {
		t.Fatal("test requires initial omitted Vertices and projected Edge headers")
	}
	now = prior.Expiration
	first, last := now.Add(time.Hour), now.Add(2*time.Hour)
	tx := f.begin(t,
		EdgeItem[string]{Tail: "isolated", Head: "renew", Weight: 2, Expiration: first},
		EdgeItem[string]{Tail: "renew", Head: "renew", Weight: 7, Expiration: last},
	)
	if f.cache.vertexCountLocked() != 2 || f.cache.appliedVertexSlotLocked("isolated").kind != appliedVertexMissing ||
		f.cache.appliedVertexSlotLocked("renew").kind != appliedVertexMissing {
		t.Fatal("prepare projected a Vertex before selection")
	}
	expected := f.cache.AppliedTombstoneWitnesses()
	published, err := f.write(t, tx, nil)
	if err != nil || published.Vertex != expected.Vertex {
		t.Fatalf("selected rows = %v, Vertex D4 changed=%t", err, published.Vertex != expected.Vertex)
	}
	if err := tx.StorageEdgeResetsPublished(expected.Edge, published.Edge); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if f.cache.VertexCount() != 2 || f.cache.appliedVertexSlotLocked("isolated").kind != appliedVertexCold {
		t.Fatal("publication did not promote the isolated endpoint or double-counted a revived endpoint")
	}
	if err := f.db.WithReadView(func(view *graphstore.ReadView) error {
		for key, want := range map[string]graphstore.Vertex[string]{"isolated": isolate, "renew": {HLC: stamp, Expiration: first}} {
			got, found, err := f.rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || !found || got != want {
				t.Fatalf("selected Vertex %q = %+v/%t/%v, want %+v", key, got, found, err, want)
			}
		}
		return view.Rows().VerifyGraphMetadata(t.Context())
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoredEdgePutEndpointProtectsOriginalPreimageThroughRepair(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	prior := graphstore.Vertex[string]{Value: "live predecessor", HLC: hlc.Timestamp{WallNs: 1}}
	f := newStoredEdgePutEndpointFixture(t, func() time.Time { return now }, false, map[string]graphstore.Vertex[string]{"live": prior})
	item := EdgeItem[string]{Tail: "live", Head: "new", Weight: 7}
	setLive := func(row graphstore.Vertex[string]) {
		f.update(t, func(gen uint64, w graphstore.Writer) error { return f.rows.PutVertex(w, gen, "live", row) })
	}
	changed := prior
	changed.Value = "different attachment"
	tx := f.begin(t, item)
	setLive(changed)
	revision := f.db.CommittedRevision()
	if _, err := f.write(t, tx, nil); !errors.Is(err, ErrStoredEdgeResetPreimage) || !errors.Is(err, graphstore.ErrInvalidRow) || f.db.CommittedRevision() != revision {
		t.Fatalf("changed fresh endpoint preimage = %v", err)
	}
	tx.Abort()
	if f.cache.EdgeCount() != 0 || f.cache.StorageError() != nil {
		t.Fatal("fresh preimage refusal changed the applied graph or fenced it")
	}
	setLive(prior)
	tx = f.begin(t, item)
	expected := f.cache.AppliedTombstoneWitnesses()
	refusal := errors.New("original WAL refused")
	if _, err := f.write(t, tx, refusal); !errors.Is(err, refusal) {
		t.Fatalf("original write = %v", err)
	}
	owners := tx.RetainForRepair()
	tx.Commit()
	for _, key := range []string{"live", "new", "unrelated"} {
		match := func(candidate string) bool { return candidate == key }
		if owners.TouchesProtectedEndpoints(match) != (key != "unrelated") || owners.TouchesWrittenEndpoints(match) != (key == "new") {
			t.Fatalf("incorrect retained endpoint scope for %q", key)
		}
	}
	setLive(changed)
	revision = f.db.CommittedRevision()
	if _, err := f.write(t, owners, nil); !errors.Is(err, graphstore.ErrInvalidRow) || errors.Is(err, ErrStoredEdgeResetPreimage) || f.db.CommittedRevision() != revision {
		t.Fatalf("repair accepted a changed original attachment or treated it as a fresh refusal: %v", err)
	}
	setLive(prior)
	published, err := f.write(t, owners, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.cache.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, owners); err != nil {
		t.Fatal(err)
	}
	if value, live := f.cache.GetVertex("live"); !live || value != prior.Value {
		t.Fatalf("retained repair rewrote live endpoint: %q/%t", value, live)
	}
	if value, live := f.cache.GetVertex("new"); !live || value != "" {
		t.Fatalf("retained repair lost its implicit Vertex: %q/%t", value, live)
	}
}

func TestStoredEdgePutEndpointDeclinesRAMSearchAndWarmPreimages(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	for _, ramSearch := range []bool{false, true} {
		name := "warm applied endpoint"
		if ramSearch {
			name = "RAM Search owns creation"
		}
		t.Run(name, func(t *testing.T) {
			f := newStoredEdgePutEndpointFixture(t, func() time.Time { return now }, ramSearch, nil)
			if !ramSearch && !f.cache.PutVertexWithExpirationHLC("a", "warm payload", time.Time{}, hlc.Timestamp{WallNs: 1}) {
				t.Fatal("failed to install pending warm endpoint")
			}
			item := EdgeItem[string]{Tail: "a", Head: "b", Weight: 7}
			tx, err := f.cache.BeginStoredLocalEdgePuts(t.Context(), []EdgeItem[string]{item}, hlc.Timestamp{WallNs: 2}, nil)
			tx.Abort()
			if err != nil || tx != nil || f.cache.StorageError() != nil || f.cache.EdgeCount() != 0 {
				t.Fatalf("staging declined endpoint proof incorrectly: %v/%v", tx, err)
			}
			outcomes, _, err := f.cache.PutEdgesCapturingStorageEffects(t.Context(), []EdgeItem[string]{item}, hlc.Timestamp{WallNs: 2}, nil, false)
			if err != nil || len(outcomes) != 1 || outcomes[0] != PutOutcomeAppliedAndLive {
				t.Fatalf("fallback Put = %v/%v", outcomes, err)
			}
			if got, live := f.cache.GetVertex("b"); !live || got != "" {
				t.Fatalf("fallback implicit endpoint = %q/%t", got, live)
			}
		})
	}
}

func TestStoredEdgePutEndpointChecksFreshIncidence(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	prior := graphstore.Vertex[string]{Value: "isolated predecessor", HLC: hlc.Timestamp{WallNs: 1}}
	f := newStoredEdgePutEndpointFixture(t, func() time.Time { return now }, false, map[string]graphstore.Vertex[string]{"tail": prior})
	tx := f.begin(t, EdgeItem[string]{Tail: "tail", Head: "new", Weight: 7})
	f.update(t, func(gen uint64, w graphstore.Writer) error {
		return putTestResetEdge(f.rows, w, gen, graphstore.EdgeKey[string]{Tail: "tail", Head: "other"},
			graphstore.Edge{HLC: prior.HLC}, graphstore.Source{HLC: prior.HLC, Weight: 1})
	})
	revision := f.db.CommittedRevision()
	if _, err := f.write(t, tx, nil); !errors.Is(err, ErrStoredEdgeResetPreimage) || !strings.Contains(err.Error(), "endpoint incidence changed") || f.db.CommittedRevision() != revision {
		t.Fatalf("changed incidence accepted an obsolete promotion: %v", err)
	}
	tx.Abort()
	if f.cache.appliedVertexSlotLocked("tail").kind != appliedVertexMissing || f.cache.StorageError() != nil {
		t.Fatal("refused incidence proof changed the endpoint projection or fenced it")
	}
}

func TestStoredEdgePutEndpointRejectsUnacknowledgedVertexD4(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	for _, phase := range []string{"plan", "prepare"} {
		t.Run(phase, func(t *testing.T) {
			f := newStoredEdgePutEndpointFixture(t, func() time.Time { return now }, false, nil)
			item := EdgeItem[string]{Tail: "a", Head: "b", Weight: 7}
			var tx *EdgeResetTransaction[string, string]
			if phase == "prepare" {
				tx = f.begin(t, item)
			}
			f.update(t, func(gen uint64, w graphstore.Writer) error {
				return f.rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "unrelated"},
					graphstore.Floor{HLC: hlc.Timestamp{WallNs: 3}, Expiration: now.Add(time.Hour)})
			})
			revision := f.db.CommittedRevision()
			var err error
			if tx == nil {
				tx, err = f.cache.BeginStoredLocalEdgePuts(t.Context(), []EdgeItem[string]{item}, hlc.Timestamp{WallNs: 2}, nil)
				if tx != nil {
					tx.Abort()
					t.Fatal("plan ignored a changed Vertex D4 witness")
				}
			} else {
				err = f.db.UpdateRows(t.Context(), func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					return tx.StoreRows(t.Context(), f.rows, snap, w, gen, StorageKeys[string]{})
				})
				tx.Abort()
			}
			if !errors.Is(err, graphstore.ErrInvalidRow) || errors.Is(err, ErrStoredEdgeResetPreimage) ||
				f.db.CommittedRevision() != revision || !errors.Is(f.cache.StorageError(), graphstore.ErrInvalidRow) || f.cache.EdgeCount() != 0 {
				t.Fatalf("unacknowledged Vertex D4 = %v, cache fault = %v", err, f.cache.StorageError())
			}
		})
	}
}

func TestStoredEdgePutEndpointFencesChangedPostimageOnRetainedAck(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	for _, name := range []string{"applied lifetime", "missing selected row", "selected payload"} {
		t.Run(name, func(t *testing.T) {
			f := newStoredEdgePutEndpointFixture(t, func() time.Time { return now }, false, nil)
			const tail = "tail"
			deadline := now.Add(time.Hour)
			tx := f.begin(t, EdgeItem[string]{Tail: tail, Head: "head", Weight: 7, Expiration: deadline})
			refusal := errors.New("original WAL refused")
			if _, err := f.write(t, tx, refusal); !errors.Is(err, refusal) {
				t.Fatalf("original write = %v", err)
			}
			owners := tx.RetainForRepair()
			tx.Commit()
			expected := f.cache.AppliedTombstoneWitnesses()
			published, err := f.write(t, owners, nil)
			if err != nil {
				t.Fatal(err)
			}
			var want string
			switch name {
			case "applied lifetime":
				f.cache.vertices.PutWithExpiration(tail, "", deadline.Add(time.Minute))
				want = "applied implicit Edge Put endpoint changed"
			case "missing selected row":
				f.update(t, func(gen uint64, w graphstore.Writer) error { return f.rows.DeleteVertex(w, gen, tail) })
				want = "differs from its postimage"
			case "selected payload":
				f.update(t, func(gen uint64, w graphstore.Writer) error {
					return f.rows.PutVertex(w, gen, tail, graphstore.Vertex[string]{Value: "unexpected payload", Expiration: deadline})
				})
				want = "endpoint payload changed"
			}
			err = f.cache.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, owners)
			if !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), want) || !errors.Is(f.cache.StorageError(), graphstore.ErrInvalidRow) {
				t.Fatalf("mismatched retained endpoint acknowledgement = %v, cache fault = %v", err, f.cache.StorageError())
			}
			if f.cache.appliedVertexSlotLocked(tail).kind != appliedVertexWarm {
				t.Fatal("mismatched acknowledgement released the applied endpoint descriptor")
			}
		})
	}
}
