package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

func TestBackupRefusesUnderfitBeforeCreatingImage(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	owner := scratch.NewVolumeBudget(8 << 10)
	if err := db.SetVolumeBudget(owner); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		w.Put(append(ServicePrefix(gen), 9), make([]byte, 64<<10))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	dir, err := os.Open(parent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	destination := filepath.Join(parent, "image")
	inspected := false
	bind := func(uint64, uint64, *tarp.Snapshot) error {
		inspected = true
		return nil
	}
	if _, err := db.Backup(ctx, destination, nil, bind); !errors.Is(err, errBackupAdmissionRequired) {
		t.Fatalf("budgeted backup without admission = %v", err)
	}
	var quote uint64
	var lease *scratch.VolumeLease
	_, err = db.Backup(ctx, destination, func(size uint64) error {
		quote = size
		var err error
		lease, err = owner.Reserve(ctx, dir, size, 1)
		return err
	}, bind)
	defer lease.Release()
	if !errors.Is(err, scratch.ErrVolumeBudget) || inspected || quote <= 64<<10 {
		t.Fatalf("destination admission = %v, quote = %d, inspected = %t", err, quote, inspected)
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused backup left a destination: %v", err)
	}
	if siblings, err := os.ReadDir(filepath.Dir(destination)); err != nil || len(siblings) != 0 {
		t.Fatalf("refused backup left temporary files: %v, %v", siblings, err)
	}
	if observation := owner.Observe(); observation != (scratch.VolumeObservation{Refusals: 1}) {
		t.Fatalf("refused copy acquired scratch: %+v", observation)
	}
}

func TestBackupBindsImageCutWhileGenerationChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	node := hlc.NodeID{8}
	db, err := OpenWithBudgets(ctx, filepath.Join(dir, "db"), node, tarpstorage.Budgets{ValueCacheBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := func(id uint64) []byte { return append(ServicePrefix(id), 'v') }
	if err := db.Update(func(id uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		batch.Put(key(id), []byte("before"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	image := filepath.Join(dir, "image")
	var digest [32]byte
	var sequence uint64
	info, err := db.Backup(ctx, image, func(uint64) error {
		// A foreground write after measurement must not change the image or bind.
		return db.Update(func(id uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(key(id), make([]byte, 64<<10))
			return nil
		})
	}, func(gen, rev uint64, snapshot *tarp.Snapshot) error {
		if gen != 1 || rev != 1 {
			t.Fatalf("backup cut generation/revision %d/%d", gen, rev)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "db" {
			t.Fatalf("native image copy began before Lantern bound the cut: %v, %v", entries, err)
		}

		wrote := make(chan error, 1)
		go func() {
			staged, err := db.BeginGeneration()
			if err != nil {
				wrote <- err
				return
			}
			defer staged.Abort()
			err = staged.Apply(func(id uint64, w Writer) error {
				w.Put(key(id), []byte("after"))
				return nil
			})
			if err == nil {
				err = staged.Publish(ctx, nil)
			}
			if err == nil {
				err = db.Reclaim(ctx)
			}
			wrote <- err
		}()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-wrote:
			if err != nil {
				return err
			}
		}
		value, err := snapshot.Get(key(gen))
		if err != nil || string(value) != "before" {
			t.Fatalf("borrowed image lost its original row: %q, %v", value, err)
		}
		sequence = snapshot.Sequence()
		digest, err = StateDigest(ctx, gen, snapshot)
		return err
	})
	if err != nil || info.LastUserSequence != sequence {
		t.Fatalf("image sequence %d, captured %d: %v", info.LastUserSequence, sequence, err)
	}

	restoredPath := filepath.Join(dir, "restored")
	restoreBudgets := tarpstorage.Budgets{BTreeMemoryBytes: 4 << 20, ValueCacheBytes: maxRecordBytes + 80}
	badBudgets := restoreBudgets
	badBudgets.ValueCacheBytes--
	if err := RestoreWithBudgets(ctx, image, restoredPath, badBudgets); !errors.Is(err, tarp.ErrInvalidOptions) {
		t.Fatalf("restore with undersized cache = %v", err)
	}
	if _, err := os.Stat(restoredPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("invalid budget published a store: %v", err)
	}
	if err := RestoreWithBudgets(ctx, image, restoredPath, restoreBudgets); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenExistingWithBudgets(ctx, restoredPath, node, restoreBudgets)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if got := restored.raw.Stats().ValueCache.LimitBytes; got != uint64(restoreBudgets.ValueCacheBytes) {
		t.Fatalf("reopened Graph cache budget = %d, want %d", got, restoreBudgets.ValueCacheBytes)
	}
	cut, err := restored.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer cut.Close()
	got, err := StateDigest(ctx, cut.Generation, cut.Snapshot)
	if err != nil || cut.Generation != 1 || cut.Revision != 1 || got != digest {
		t.Fatalf("restored cut generation/revision %d/%d, digest %x, error %v", cut.Generation, cut.Revision, got, err)
	}

	rejected := filepath.Join(dir, "rejected")
	invalid := errors.New("reject witness")
	if _, err := db.Backup(ctx, rejected, nil, func(uint64, uint64, *tarp.Snapshot) error { return invalid }); !errors.Is(err, invalid) {
		t.Fatalf("backup did not propagate bind failure: %v", err)
	}
	if _, err := os.Stat(rejected); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed bind published a backup: %v", err)
	}
}

func TestNativeBackupAndRestoreRejectIncorrectSelectedSourceCount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		count   uint64
		missing bool
	}{
		{name: "too few", count: 1},
		{name: "too many", count: 3},
		{name: "missing", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			db, rows := openGraphSealTestStore(t)
			key := EdgeKey[string]{Tail: "a\x00", Head: "selected"}
			// Keep an old scope of the same Edge in the active generation.
			// It belongs in the physical hash, but outside the new count.
			old := sourceRetirementDebt{
				edge: rowcodec.EdgeTuple{
					Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: 1, Family: rowcodec.EdgeFamily},
					Tail:   key.Tail, Head: key.Head,
				},
				incarnation: 1, lastOrdinal: 1, pairs: 1,
			}
			var debtBatch tarp.WriteBatch
			stageRetiredSourceFixture(t, &debtBatch, &old, db.NodeID())
			putSourceRetirementFixture(t, &debtBatch, 1, old)
			retired := db.head
			retired.sourceRetirement = 1
			if err := retired.advance(); err != nil {
				t.Fatal(err)
			}
			if err := db.commit(retired, &debtBatch); err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
				if err := rows.StageEdgeSources(ctx, writer, key, nil, &Edge{}, func(edits *EdgeSourceEdits) error {
					return errors.Join(
						edits.Replace(SourceID{}, nil, &Source{Weight: 1}),
						edits.Replace(SourceID{ContribID: [24]byte{1}}, nil, &Source{Weight: 2, Expiration: time.Unix(100, 0)}),
					)
				}); err != nil {
					return err
				}
				return errors.Join(
					rows.PutEdge(writer, gen, EdgeKey[string]{Tail: "a", Head: "earlier"}, Edge{}),
					rows.PutEdge(writer, gen, EdgeKey[string]{Tail: "z", Head: "later"}, Edge{}),
					rows.MarkSourceOrder(writer, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			bind := func(gen, _ uint64, snapshot *tarp.Snapshot) error {
				_, err := StateDigest(ctx, gen, snapshot)
				return err
			}
			if _, err := db.Backup(ctx, filepath.Join(dir, "valid"), nil, bind); err != nil {
				t.Fatalf("backup rejected the exact Source count: %v", err)
			}
			if err := db.Update(func(gen uint64, snapshot *tarp.Snapshot, batch *tarp.WriteBatch) error {
				physical, err := rows.edgeKey(gen, rowcodec.EdgeFamily, key)
				if err != nil {
					return err
				}
				value, err := snapshot.Get(physical)
				if err != nil {
					return err
				}
				header, err := decodeScopedEdge(value)
				if err != nil {
					return err
				}
				if tc.missing {
					batch.Put(physical, encodeEdge(header.edge))
				} else {
					header.sourcePairs = tc.count
					batch.Put(physical, encodeScopedEdge(header))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			rejected := filepath.Join(dir, "rejected")
			if _, err := db.Backup(ctx, rejected, nil, bind); !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("backup with the wrong selected count returned %v", err)
			}
			if _, err := os.Stat(rejected); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("failed census published a backup: %v", err)
			}

			// A storage-valid archive can carry the wrong application count.
			// Check the same private cut the Server verifies before its rename.
			rawImage := filepath.Join(dir, "raw-image")
			if err := db.raw.Backup(ctx, rawImage); err != nil {
				t.Fatal(err)
			}
			privatePath := filepath.Join(dir, "private-restore")
			if err := Restore(ctx, rawImage, privatePath); err != nil {
				t.Fatalf("archive is not a valid native storage image: %v", err)
			}
			restored, err := OpenExisting(ctx, privatePath, db.NodeID())
			// Reopen may detect the missing scope header while checking the
			// old retirement descriptor, before verifying the active count.
			if tc.missing && errors.Is(err, ErrInvalidRow) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = restored.Close() })
			if err := restored.WithReadView(func(view *ReadView) error {
				return bind(view.Generation, view.Revision, view.Snapshot)
			}); !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("private restore with the wrong selected count returned %v", err)
			}
		})
	}
}

func TestStateDigestWithInsertedServiceRowMatchesNativeCommit(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key := func(family byte) []byte { return append(ServicePrefix(1), family) }
	if err := db.UpdateServiceRows(ctx, func(_ uint64, _ *tarp.Snapshot, rows Writer) error {
		rows.Put(key(2), []byte("two"))
		rows.Put(key(4), []byte("four"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, family := range []byte{1, 3, 5} {
		var prospective [32]byte
		value := []byte{family, 0, 0xff}
		if err := db.WithReadView(func(view *ReadView) (err error) {
			prospective, err = StateDigestWithInsertedServiceRow(ctx, view.Generation, view.Snapshot, key(family), value)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateServiceRows(ctx, func(_ uint64, _ *tarp.Snapshot, rows Writer) error {
			rows.Put(key(family), value)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.WithReadView(func(view *ReadView) error {
			actual, err := StateDigest(ctx, view.Generation, view.Snapshot)
			if err != nil || actual != prospective {
				return fmt.Errorf("family %d predicted %x, committed %x: %v", family, prospective, actual, err)
			}
			if _, err := StateDigestWithInsertedServiceRow(ctx, view.Generation, view.Snapshot, key(family), value); !errors.Is(err, ErrInvalidRow) {
				return fmt.Errorf("occupied family %d was accepted: %v", family, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStateDigestRejectsWrongWidthGraphRows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		family byte
	}{
		{"Vertex attachment", rowcodec.VertexFamily},
		{"Vertex header", rowcodec.VertexMetadataFamily},
		{"scoped Edge header", rowcodec.EdgeFamily},
		{"Source", rowcodec.SourceFamily},
		{"Source order row", rowcodec.SourceOrderFamily},
		{"Edge floor census", edgeFloorCensusFamily},
		{"Vertex tombstone revision", vertexTombstoneRevisionFamily},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, rows := openGraphSealTestStore(t)
			edge := EdgeKey[string]{Tail: "wide\x00", Head: "target"}
			source := Source{HLC: hlc.Timestamp{WallNs: 3, NodeID: db.NodeID()}, Weight: -2}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
				b.Put(append(ServicePrefix(gen), 'v'), []byte("opaque service record"))
				if tc.family == edgeFloorCensusFamily {
					putEdgeFloorCensus(b, gen, 1, EdgeFloorCensus{})
				}
				if tc.family == vertexTombstoneRevisionFamily {
					b.Put(append(ServicePrefix(gen), tc.family), binary.BigEndian.AppendUint64(nil, 1))
				}
				return errors.Join(rows.PutVertex(b, gen, edge.Tail, Vertex[string]{Value: strings.Repeat("wide", 256<<10)}),
					putResetForTest(rows, b, gen, edge, Edge{}, source), rows.MarkSourceOrder(b, gen))
			}); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			want, err := StateDigest(ctx, old.Generation, old.Snapshot)
			if err != nil {
				t.Fatal(err)
			}
			var key []byte
			switch tc.family {
			case rowcodec.VertexFamily, rowcodec.VertexMetadataFamily:
				key, err = rows.vertexKey(old.Generation, tc.family, edge.Tail)
			case rowcodec.EdgeFamily:
				key, err = rows.edgeKey(old.Generation, tc.family, edge)
			case edgeFloorCensusFamily, vertexTombstoneRevisionFamily:
				key = append(ServicePrefix(old.Generation), tc.family)
			default:
				selected, err := rows.SelectedEdgeSources(ctx, old, edge)
				if err != nil || !selected.found {
					t.Fatalf("fixture has no selected scope: %v", err)
				}
				tuple, err := scopedSourceTuple(selected.pair, selected.header.incarnation, SourceID{})
				if err != nil {
					t.Fatal(err)
				}
				if tc.family == rowcodec.SourceFamily {
					key, err = tuple.PrimaryKey()
				} else {
					key, err = tuple.OrderKey(source.HLC)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			valid, err := old.Snapshot.Get(key)
			if err != nil {
				t.Fatal(err)
			}
			write := func(value []byte) {
				t.Helper()
				if err := db.Update(func(_ uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
					b.Put(key, value)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			malformed := []byte("not a canonical graph record")
			if tc.family == rowcodec.EdgeFamily {
				malformed = []byte("unscoped Edge header has the old logical width")[:logicalEdgeValueBytes]
			}
			write(malformed)
			revision := db.CommittedRevision()
			var refusedDigest [32]byte
			var refused error
			if err := db.WithReadView(func(view *ReadView) error {
				refusedDigest, refused = StateDigest(ctx, view.Generation, view.Snapshot)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !errors.Is(refused, ErrInvalidRow) || refusedDigest != ([32]byte{}) {
				t.Fatalf("invalid %s width produced digest %x, error %v", tc.name, refusedDigest, refused)
			}
			if db.CommittedRevision() != revision {
				t.Fatal("refused digest changed the selected revision")
			}
			if digest, err := StateDigest(ctx, old.Generation, old.Snapshot); err != nil || digest != want {
				t.Fatalf("old pin lost the original digest: %x/%v", digest, err)
			}
			write(valid)
			if err := db.WithReadView(func(view *ReadView) error {
				digest, err := StateDigest(ctx, view.Generation, view.Snapshot)
				if err != nil || digest != want {
					t.Fatalf("corrected row changed the exact physical digest: %x/%v, want %x", digest, err, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
