package graphcache

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestTerminalEndpointIncidenceProofStopsAtFirstExtraMembership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    uint64
		rows    int
		visited int
		invalid bool
	}{
		{name: "complete", want: 3, rows: 3, visited: 3},
		{name: "missing", want: 3, rows: 2, visited: 2, invalid: true},
		{name: "additional", want: 3, rows: 20, visited: 4, invalid: true},
		{name: "unexpected membership of zero-degree endpoint", rows: 20, visited: 1, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visited := 0
			rows := func(yield func(int, error) bool) {
				for i := range tc.rows {
					visited++
					if !yield(i, nil) {
						return
					}
				}
			}
			err := checkMaintenanceIncidenceCount(rows, tc.want)
			if (err != nil) != tc.invalid || tc.invalid && !errors.Is(err, graphstore.ErrInvalidRow) || visited != tc.visited {
				t.Fatalf("checked %d memberships, error %v, want %d/%t", visited, err, tc.visited, tc.invalid)
			}
		})
	}
}

func TestReceiptTerminalExpiryReleasesFiniteEndpointFromCertifiedTopology(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	codec := new(expiryRetryKeyCodec)
	rows, err := graphstore.NewRows[string, string](codec, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(7000, 0).UTC()
	at, vertexDeadline := now.Add(time.Minute), now.Add(time.Hour)
	stamp := hlc.Timestamp{WallNs: 3}
	// Ordered encoding makes this Edge key wider than the discovery target.
	retiring := graphstore.EdgeKey[string]{Tail: "data:a", Head: "data:wide-" + strings.Repeat("\x00", 1<<19)}
	vertex := graphstore.Vertex[string]{Value: "original", Expiration: vertexDeadline, HLC: hlc.Timestamp{WallNs: 1}}
	tombstoneKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: retiring.Tail, Head: retiring.Head}
	tombstone := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 2}, Expiration: vertexDeadline}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, retiring.Tail, vertex),
			rows.PutVertex(w, gen, retiring.Head, vertex),
			rows.PutFloor(w, gen, tombstoneKey, tombstone),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rows.EnsureSourceOrder(ctx, db), rows.EnsureIncomingEdgeIndex(ctx, db),
		db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	if graph.vertices.Count() != 0 {
		t.Fatal("certified Receipt restore retained isolated finite descriptors")
	}

	// Receipt Create leaves its promoted cold descriptors on the serving cut.
	source := graphstore.Source{HLC: stamp, Weight: 1, Expiration: at}
	tx, err := graph.BeginEdgeCreate(t.Context(), []EdgeItem[string]{
		{Tail: retiring.Tail, Head: retiring.Head, Weight: source.Weight, Expiration: source.Expiration},
	}, stamp, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if result := tx.Result(); !slices.Equal(result, []CreateOutcome{CreateOutcomeCreatedAndLive}) {
		t.Fatalf("Receipt Create = %v", result)
	}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](retiring)}, SkipImplicitVertices: true}
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, keys)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	graph.StoragePublished(keys)
	if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys); err != nil {
		t.Fatal(err)
	}
	if err := tx.StorageCreateEdgesSettled(ctx); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	checkDescriptors := func(want bool) {
		t.Helper()
		for _, key := range [...]string{retiring.Tail, retiring.Head} {
			_, expires, resident, cold := graph.vertices.PeekResident(key)
			if resident != want || resident && (!cold || !expires.Equal(vertexDeadline)) {
				t.Fatalf("finite endpoint: resident=%t cold=%t expiry=%v, want resident=%t", resident, cold, expires, want)
			}
		}
	}
	checkDescriptors(true)

	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})
	now = at
	refused := &tarp.OpError{Operation: "expiry", Phase: "prepare", Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
	var gates int
	var before graphstore.ExpiryCursor
	owner := storageMaintenance{ownsSettledGraph: true, run: func(commit func() error) error {
		gates++
		if gates == 2 {
			before = graph.storage.onlineExpiry.cursor
			codec.encodeErr = refused
			defer func() { codec.encodeErr = nil }()
		}
		return commit()
	}}
	_, _, _, err = graph.reclaimOnlineStorageWithOwner(ctx, owner, at)
	sweep := graph.storage.onlineExpiry
	if !errors.Is(err, refused) || graph.StorageError() != nil || db.CommittedRevision() != old.Revision+1 ||
		sweep == nil || sweep.stats.ExpiredContributions != 1 || sweep.edges != 0 || !reflect.DeepEqual(sweep.cursor, before) ||
		graph.AppliedTombstoneWitnesses() != published || graph.EdgeCount() != 1 {
		t.Fatalf("certain refusal changed the terminal Edge cut: %v", err)
	}
	checkDescriptors(true)

	now = at.Add(time.Second)
	owner.run = func(commit func() error) error { return commit() }
	if turn, err := graph.reclaimOnlineStorageTurn(ctx, owner, now, 1); err != nil || !turn.more || graph.storage.onlineExpiry != sweep ||
		!sweep.at.Equal(at) || sweep.edges != 1 || db.CommittedRevision() != old.Revision+2 {
		t.Fatalf("terminal Edge retry = %+v/%v", turn, err)
	}
	checkDescriptors(false)
	if graph.EdgeCount() != 0 || graph.VertexCount() != 2 {
		t.Fatal("terminal cleanup changed Vertex ownership or retained the settled Edge")
	}
	if before, found, err := rows.GetSource(old.Snapshot, old.Generation, retiring, graphstore.SourceID{}); err != nil || !found || !before.Equal(source) {
		t.Fatalf("old pin lost the retired Source: %+v/%t/%v", before, found, err)
	}
	if degree, err := rows.GetTopologyDegree(old.Snapshot, old.Generation, retiring.Head); err != nil || degree != (graphstore.TopologyDegree{In: 1}) {
		t.Fatalf("old pin lost the selected incoming degree: %+v/%v", degree, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, retiring); err != nil {
			return err
		}
		for _, key := range [...]string{retiring.Tail, retiring.Head} {
			if actual, found, err := rows.GetVertex(view.Snapshot, view.Generation, key); err != nil || !found || actual != vertex {
				t.Fatalf("released descriptor changed its finite primary: %+v/%t/%v", actual, found, err)
			}
			if degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, key); err != nil || degree != (graphstore.TopologyDegree{}) {
				t.Fatalf("selected degree = %+v/%v", degree, err)
			}
		}
		floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), retiring)
		if err != nil || floors.Barrier != stamp || floors.Tombstone != tombstone {
			t.Fatalf("selected Edge floors = %+v/%v", floors, err)
		}
		witness, err := view.EdgeTombstoneWitness(ctx)
		if err != nil || witness != graph.AppliedTombstoneWitnesses().Edge || witness == published.Edge {
			t.Fatalf("selected Edge witness = %+v/%v", witness, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
