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

func TestOnlineSourceExpiryChecksWholeWriterChunkBeforeCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "grouped Source expirations"},
		{name: "changed writer header", want: "writer header differs"},
		{name: "unowned missing projection", want: "no applied Edge owner"},
		{name: "overdrawn projection", want: "exceed the committed Edge projection count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			due := time.Now().UTC().Add(time.Minute)
			edge := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			create := func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string]) error {
				return errors.Join(
					rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ContribID{1}}, nil, &graphstore.Source{Weight: 23, Expiration: due, HLC: stamp(2)}),
					rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ContribID{2}}, nil, &graphstore.Source{Weight: -7, Expiration: due, HLC: stamp(3)}),
					rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ContribID{3}}, nil, &graphstore.Source{Weight: -1 << 24, HLC: stamp(4)}),
					rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ContribID{4}}, nil, &graphstore.Source{Weight: 1, HLC: stamp(5)}),
					rows.MarkSourceOrder(w, gen),
				)
			}
			graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, create)
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			before, found, err := rows.GetEdge(old.Snapshot, old.Generation, edge)
			if err != nil || !found {
				t.Fatalf("original header = %+v/%t/%v", before, found, err)
			}
			wantHeader := before
			bucket := graph.edges.bucket(edge.Tail, edge.Head)
			switch tc.name {
			case "changed writer header":
				wantHeader.LastOrdinal++
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.UpdateEdge(w, gen, edge, wantHeader)
				}); err != nil {
					t.Fatal(err)
				}
			case "unowned missing projection":
				if graph.removeEdgeBucketLocked(edge.Tail, edge.Head) != bucket {
					t.Fatal("fixture lost the original bucket")
				}
			case "overdrawn projection":
				bucket.fold.Count = 1
			}

			revision := db.CommittedRevision()
			maintenance := storageMaintenance{run: func(commit func() error) error { return commit() }, ownsSettledGraph: true}
			_, removed, _, err := graph.reclaimOnlineStorageWithOwner(ctx, maintenance, due)
			if tc.want == "" {
				if err != nil || removed != 0 || bucket.fold.Count != 3 || !bucket.storedSummaryInvalid {
					t.Fatalf("grouped Source expiry = %d/%v; projection %+v", removed, err, bucket.fold)
				}
				if got := graph.LastGCSweepStats().ExpiredContributions; got != 2 {
					t.Fatalf("expired Source count = %d", got)
				}
			} else if !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), tc.want) ||
				!errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) || revision != db.CommittedRevision() {
				t.Fatalf("invalid Source expiry advanced its writer cut: %v, fault %v", err, graph.StorageError())
			}

			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if got, found, err := rows.GetEdge(view.Snapshot, view.Generation, edge); err != nil || !found || got != wantHeader {
					t.Fatalf("Source expiry changed Edge header: %+v/%t/%v", got, found, err)
				}
				for i := byte(1); i <= 2; i++ {
					id := graphstore.SourceID{ContribID: ContribID{i}}
					if got, found, err := rows.GetSource(old.Snapshot, old.Generation, edge, id); err != nil || !found || !got.Expiration.Equal(due) {
						t.Fatalf("old pin Source %d = %+v/%t/%v", i, got, found, err)
					}
					if _, found, err := rows.GetSource(view.Snapshot, view.Generation, edge, id); err != nil || found != (tc.want != "") {
						t.Fatalf("selected Source %d = %t/%v", i, found, err)
					}
				}
				if tc.want == "" {
					detail, err := rows.OrderedEdgeAt(ctx, view.Rows(), edge, due)
					if err != nil || !detail.Found || detail.Weight != 1 {
						t.Fatalf("surviving float32 fold = %+v/%v", detail, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
