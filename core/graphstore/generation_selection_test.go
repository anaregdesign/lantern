package graphstore

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestGenerationSelectionWitnessMatchesSelectedCutAcrossReopen(t *testing.T) {
	for _, name := range []string{"select with pin", "resume interrupted selection"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, rows := openGraphSealTestStore(t)
			directory, node := db.Directory(), db.NodeID()
			if err := db.InitializeNodeBinding(ctx, [32]byte{7}); err != nil {
				t.Fatal(err)
			}
			serviceKey := func(gen uint64) []byte { return append(ServicePrefix(gen), 12) }
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
				writer.Put(serviceKey(gen), []byte("before relay"))
				return rows.PutVertex(writer, gen, "tail", Vertex[string]{Value: "before Vertex"})
			}); err != nil {
				t.Fatal(err)
			}
			// Both cuts own the same debt. The predecessor hashes its physical
			// rows in the active image and the successor hashes it out of band.
			key := EdgeKey[string]{Tail: "tail", Head: "head"}
			debt := sourceRetirementDebt{edge: rowcodec.EdgeTuple{
				Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: db.head.active, Family: rowcodec.EdgeFamily},
				Tail:   key.Tail, Head: key.Head,
			}, incarnation: 1, lastOrdinal: 2, pairs: 2}
			var batch tarp.WriteBatch
			stageRetiredSourceFixture(t, &batch, &debt, node)
			putSourceRetirementFixture(t, &batch, db.head.active, debt)
			before := db.head
			before.sourceRetirement = before.active
			if err := before.advance(); err != nil {
				t.Fatal(err)
			}
			if err := db.commit(before, &batch); err != nil {
				t.Fatal(err)
			}
			readPoint := func(view *ReadView) (GenerationSelectionPoint, error) {
				digest, err := StateDigest(ctx, view.Generation, view.Snapshot)
				return GenerationSelectionPoint{Generation: view.Generation, Revision: view.Revision, Digest: digest}, err
			}
			var beforePoint GenerationSelectionPoint
			if err := db.WithReadView(func(view *ReadView) error {
				var err error
				beforePoint, err = readPoint(view)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			target, err := db.BeginSnapshotGenerationContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := target.Apply(func(gen uint64, writer Writer) error {
				writer.Put(serviceKey(gen), []byte("after relay"))
				stamp := hlc.Timestamp{WallNs: 3, NodeID: node}
				return errors.Join(
					rows.PutVertex(writer, gen, key.Tail, Vertex[string]{Value: "after Vertex"}),
					rows.PutVertex(writer, gen, key.Head, Vertex[string]{Value: "after endpoint"}),
					rows.PutEdge(writer, gen, key, Edge{HLC: stamp}),
					rows.ReplaceSource(writer, gen, key, SourceID{}, nil, &Source{HLC: stamp, Weight: 5}),
					rows.ReplaceSource(writer, gen, key, SourceID{ContribID: [24]byte{1}}, nil, &Source{HLC: stamp, Weight: 9}),
					rows.MarkIncomingEdgeIndex(writer, gen), rows.MarkSourceOrder(writer, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(target.BuildTopologyStats(ctx), target.BuildVertexTombstoneDeadlines(ctx)); err != nil {
				t.Fatal(err)
			}
			if err := rows.SealStagedGraph(ctx, target, time.Unix(100, 0)); err != nil {
				t.Fatal(err)
			}
			var witness GenerationSelectionWitness
			validate := func(active, staged uint64, snap *tarp.Snapshot) error {
				if active != beforePoint.Generation || staged != target.ID() {
					t.Fatalf("selector verified %d → %d", active, staged)
				}
				found, err := snap.Get(serviceKey(staged))
				if err != nil || string(found) != "after relay" {
					t.Fatalf("candidate service record = %q/%v", found, err)
				}
				if _, err := StateDigest(ctx, staged, snap); !errors.Is(err, ErrInvalidManifest) {
					t.Fatalf("hidden generation exposed as selected: %v", err)
				}
				return nil
			}
			stop := errors.New("interrupt after durable witness")
			interrupted := name == "resume interrupted selection"
			view, _, selected, err := target.PublishAndPinSealedGraphWithSelectionWitness(ctx, validate, TombstoneWitnesses{},
				func(point GenerationSelectionWitness) error {
					witness = point
					if point.Before != beforePoint || point.After.Generation != target.ID() ||
						point.After.Revision != beforePoint.Revision+1 || point.After.Digest == beforePoint.Digest ||
						db.CommittedRevision() != beforePoint.Revision {
						t.Fatalf("selection witness has the wrong cuts: %+v", point)
					}
					if interrupted {
						return stop
					}
					return nil
				})
			if interrupted {
				if !errors.Is(err, stop) || selected || view != nil || db.CommittedRevision() != beforePoint.Revision {
					t.Fatalf("refused selection = %v/%t/%v", view, selected, err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db, err = OpenExisting(ctx, directory, node)
				if err != nil {
					t.Fatal(err)
				}
				restarted := db
				t.Cleanup(func() { _ = restarted.Close() })
				wrong := witness
				wrong.After.Digest[0] ^= 1
				if err := db.ResumeGenerationSelection(ctx, wrong, nil); !errors.Is(err, ErrGenerationChanged) || db.CommittedRevision() != beforePoint.Revision {
					t.Fatalf("different candidate resumed: %v", err)
				}
				if err := db.ResumeGenerationSelection(ctx, witness, validate); err != nil {
					t.Fatal(err)
				}
			} else {
				if err != nil || !selected || view == nil {
					t.Fatalf("selected pin = %v/%t/%v", view, selected, err)
				}
				pinned, err := readPoint(view)
				if err := errors.Join(err, view.Close()); err != nil || pinned != witness.After {
					t.Fatalf("selected pin = %+v/%v, want %+v", pinned, err, witness.After)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenExisting(ctx, directory, node)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err := reopened.WithReadView(func(view *ReadView) error {
				point, err := readPoint(view)
				if point != witness.After || err != nil || reopened.snapshotGeneration.Load() != witness.Before.Generation {
					t.Fatalf("reopened cut = %+v/%v, want %+v", point, err, witness.After)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
