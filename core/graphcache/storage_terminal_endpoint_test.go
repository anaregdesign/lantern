package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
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
	now := time.Now().UTC()
	at, vertexDeadline := now.Add(time.Minute), now.Add(time.Hour)
	stamp := hlc.Timestamp{WallNs: 1}
	prior := graphstore.Source{HLC: stamp, Weight: 1 << 24}
	elapsed := prior
	elapsed.Expiration = at
	retiring := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	retained := graphstore.EdgeKey[string]{Tail: "b", Head: "other"}
	_, db, rows := newStoredEdgeReadTestGraph(t, vertexDeadline, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string]) error {
		return errors.Join(
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{}, &prior, &elapsed),
			rows.PutVertex(w, gen, "other", graphstore.Vertex[string]{Value: "independent"}),
			putTestResetEdge(rows, w, gen, retained, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 4}),
		)
	})
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	if _, _, resident, _ := graph.vertices.PeekResident("a"); resident {
		t.Fatal("certified Receipt restore retained the finite connected endpoint")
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
	now = at
	owner := storageMaintenance{run: func(commit func() error) error { return commit() }, ownsSettledGraph: true}
	if _, removed, dangling, err := graph.reclaimOnlineStorageWithOwner(ctx, owner, at); err != nil || removed != 1 || dangling != 0 {
		t.Fatalf("Receipt terminal Source retirement = %d/%d/%v", removed, dangling, err)
	}
	if _, _, resident, _ := graph.vertices.PeekResident("a"); resident {
		t.Fatal("acknowledged Receipt maintenance retained the isolated finite descriptor")
	}
	if graph.EdgeCount() != 1 || graph.VertexCount() != 3 || graph.edges.count() != 0 {
		t.Fatal("terminal cleanup changed physical Vertex ownership or settled Edge occupancy")
	}
	if _, found, err := graph.ReadVertex("a"); err != nil || !found {
		t.Fatalf("released descriptor lost its live finite primary: %t/%v", found, err)
	}
	if before, found, err := rows.GetSource(old.Snapshot, old.Generation, retiring, graphstore.SourceID{}); err != nil || !found || !before.Equal(elapsed) {
		t.Fatalf("old pin lost the retired Source: %+v/%t/%v", before, found, err)
	}
	if before, found, err := rows.GetVertexMetadata(old.Snapshot, old.Generation, "a"); err != nil || !found || !before.Expiration.Equal(vertexDeadline) {
		t.Fatalf("old pin lost the finite endpoint: %+v/%t/%v", before, found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, retiring); err != nil || found {
			t.Fatalf("selected cut retained an elapsed Edge header: %t/%v", found, err)
		}
		if keep, found, err := rows.GetSource(view.Snapshot, view.Generation, retained, graphstore.SourceID{}); err != nil || !found || keep.Weight != 4 {
			t.Fatalf("selected cut changed an independent Source: %+v/%t/%v", keep, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
