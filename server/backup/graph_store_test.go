package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

func TestGraphStoreRecoveryPoint(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{7}
	db, err := graphstore.Open(ctx, filepath.Join(t.TempDir(), "graph"), node)
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCache[string, *pb.Vertex](0)
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	stage, err := dataruntime.RestoreGraphStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	rt, err := dataruntime.NewTarpGraphServingRuntime(t.Context(), graph, db, mutationlog.Options{Capacity: 16}, stage, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	budget := scratch.NewVolumeBudget(1 << 20)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	svc := rt.Executor()
	cfg := Config{NamespaceFormat: keyspace.Version, Dir: t.TempDir(), InstanceID: "nodeA", Interval: time.Hour, Retain: 2, RestoreOnStart: true, RestoreRequired: true}
	b := NewGraphStore(rt, cfg, nil, nil)
	put := func(value string) {
		t.Helper()
		_, err := svc.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "data:key", Value: &pb.Vertex_String_{String_: value}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	point := func() (string, [32]byte) {
		t.Helper()
		stats, err := b.BackupNow(ctx)
		if err != nil || stats.Bytes <= 0 || budget.Observe() != (scratch.VolumeObservation{}) {
			t.Fatalf("budgeted backup %+v %v, volume %+v", stats, err, budget.Observe())
		}
		points, err := b.graphPoints(ctx)
		if err != nil || len(points) == 0 {
			t.Fatal(points, err)
		}
		dir := filepath.Join(cfg.Dir, points[0].name)
		raw, err := os.ReadFile(filepath.Join(dir, cutFile))
		if err != nil {
			t.Fatal(err)
		}
		return dir, sha256.Sum256(raw)
	}
	put("first")
	old, firstHash := point()
	put("second")
	remote := hlc.NodeID{8}
	if err := svc.ApplyMutation(ctx, &pb.Mutation{
		Seq: 1, Origin: remote[:], NamespaceFormat: keyspace.Version,
		Hlc: &pb.HLCTimestamp{WallNs: time.Now().UnixNano(), NodeId: remote[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: "data:remote"},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	newest, newHash := point()
	if _, err = b.PreviewRetention(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if firstHash == newHash {
		t.Fatal("same digest for different cuts")
	}
	target := filepath.Join(t.TempDir(), "restored")
	if err = RestoreGraphStore(ctx, old, target, cfg.InstanceID, node, newHash); err == nil {
		t.Fatal("wrong independent digest accepted")
	}
	if err = RestoreGraphStore(ctx, newest, target, cfg.InstanceID, hlc.NodeID{}, newHash); err == nil {
		t.Fatal("restore accepted a missing independent node ID")
	}
	if err = RestoreGraphStore(ctx, newest, target, cfg.InstanceID, hlc.NodeID{8}, newHash); !errors.Is(err, graphstore.ErrNodeMismatch) {
		t.Fatal(err)
	}
	if err = RestoreGraphStoreOnStartup(ctx, target, node, cfg); err != nil {
		t.Fatal(err)
	}
	restored, err := graphstore.OpenExisting(ctx, target, node)
	if err != nil {
		t.Fatal(err)
	}
	v, err := restored.Read()
	if err != nil {
		t.Fatal(err)
	}
	row, ok, err := rows.GetVertex(v.Snapshot, v.Generation, "data:key")
	if err != nil || !ok || row.Value.GetString_() != "second" {
		t.Fatalf("restored vertex %+v ok=%v err=%v", row, ok, err)
	}
	w, err := dataruntime.ReadTarpBackupWitness(ctx, node, v.Generation, v.Snapshot, cfg.NamespaceFormat)
	if err != nil || w.LocalSeq != 3 || w.Author.Origin != node || w.Author.LastSeq != 2 ||
		w.Author.LastHLC.NodeID != node || w.Author.LastHLC.WallNs <= 0 || w.OriginCount != 2 ||
		w.OriginRoot == ([32]byte{}) || w.LocalOriginalDigest == ([32]byte{}) {
		t.Fatal(w, err)
	}
	v.Close()
	restored.Close()
	if err = RestoreGraphStore(ctx, newest, target, cfg.InstanceID, node, newHash); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(newest, cutFile))
	if err != nil {
		t.Fatal(err)
	}
	var tampered graphStoreCut
	if err = json.Unmarshal(raw, &tampered); err != nil {
		t.Fatal(err)
	}
	tampered.Rows[0] ^= 1
	corrupt := bytes.Replace(raw, []byte(`"Revision":`), []byte(`"Revision":1`), 1)
	if err := os.WriteFile(filepath.Join(newest, cutFile), corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if preview, err := b.PreviewRetention(ctx, 1); err == nil && preview.PruneBackups > 0 {
		t.Fatal("retention counted an accidentally corrupted cut")
	}
	bad, err := marshalGraphCut(tampered)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(newest, cutFile), bad, 0600); err != nil {
		t.Fatal(err)
	}
	rejected := filepath.Join(t.TempDir(), "rejected")
	if err = RestoreGraphStore(ctx, newest, rejected, cfg.InstanceID, node, sha256.Sum256(bad)); err == nil {
		t.Fatal("mismatch with restored graph accepted")
	}
	if _, err = os.Lstat(rejected); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := RestoreGraphStoreOnStartup(ctx, rejected, node, cfg); err == nil {
		t.Fatal("startup fell back from the damaged highest point")
	}
	if _, err := os.Lstat(rejected); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed startup restore published its target: %v", err)
	}
	if err = os.WriteFile(filepath.Join(newest, cutFile), raw, 0600); err != nil {
		t.Fatal(err)
	}
	put("third")
	point()
	if _, err = os.Lstat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("retention failed", err)
	}
	preview, err := b.PreviewRetention(ctx, 1)
	if err != nil || !preview.Complete || preview.ValidBackups != 2 || preview.PruneBackups != 1 || preview.PruneBytes == 0 {
		t.Fatalf("preview %+v, %v", preview, err)
	}
}

func TestGraphStoreRecoveryPointUsesOwnedRuntime(t *testing.T) {
	ctx := t.Context()
	open := func(node hlc.NodeID, value string) (*dataruntime.ServingRuntime, dataruntime.TarpBackupWitness, [sha256.Size]byte) {
		t.Helper()
		graph := graphcache.NewGraphCache[string, *pb.Vertex](0)
		rt, err := dataruntime.OpenGraphDatabase(ctx, filepath.Join(t.TempDir(), "graph"), node, graph, mutationlog.Options{Capacity: 8}, keyspace.Version)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		primary := rt.Executor()
		if err := rt.CertifyInstallation(primary, rt.Replication()); err != nil {
			t.Fatal(err)
		}
		if _, err := primary.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: "data:source", Value: &pb.Vertex_String_{String_: value},
		}}); err != nil {
			t.Fatal(err)
		}
		var cut dataruntime.TarpBackupWitness
		var rows [sha256.Size]byte
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			cut, err = rt.TarpBackupWitness(view.Snapshot, view.Generation)
			if err == nil {
				rows, err = graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
			}
			return err
		}); err != nil || cut.LocalSeq != 1 {
			t.Fatalf("source node %x has Relay tip %d, err=%v", node, cut.LocalSeq, err)
		}
		return rt, cut, rows
	}

	source, want, wantRows := open(hlc.NodeID{0x71}, "primary value")
	foreign, otherCut, otherRows := open(hlc.NodeID{0x72}, "foreign value")
	if wantRows == otherRows {
		t.Fatal("fixture did not commit distinct cuts")
	}
	cfg := Config{Dir: t.TempDir(), InstanceID: "owner", NamespaceFormat: keyspace.Version, Interval: time.Hour, Retain: 1}
	owner := NewGraphStore(source, cfg, nil, nil)
	if !owner.UsesExecutor(source.Executor()) || owner.UsesExecutor(foreign.Executor()) ||
		owner.UsesExecutor(dataruntime.NewExecutor(source.GraphCache())) {
		t.Fatal("physical producer did not retain the exact executor")
	}
	if err := owner.AvailableProduction(); err != nil {
		t.Fatalf("disabled owner unavailable for adoption: %v", err)
	}
	stats, err := owner.BackupNow(ctx)
	if err != nil || stats.PointID == 0 || stats.Members != 2 {
		t.Fatalf("manual backup = %+v, %v", stats, err)
	}
	dir := filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(stats.PointID))
	point, _, _, err := loadGraphPoint(ctx, dir, cfg.InstanceID, stats.PointID, cfg.NamespaceFormat)
	if err != nil {
		t.Fatal(err)
	}
	if point.Application != want || point.Rows != wantRows {
		t.Fatalf("verified recovery point captured foreign cut=%t (node=%x, Relay tip=%d, rows=%x); want node=%x, Relay tip=%d, rows=%x",
			point.Application == otherCut && point.Rows == otherRows, point.Application.NodeID, point.Application.LocalSeq, point.Rows,
			want.NodeID, want.LocalSeq, wantRows)
	}
	t.Logf("verified physical point binds node %x at Relay tip %d and rows %x, not foreign node %x", want.NodeID, want.LocalSeq, wantRows, otherCut.NodeID)
}

func TestGraphStoreUnlimitedRetentionAdvancesPastHighestCanonicalPoint(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig(t.TempDir())
	cfg.Retain = 0
	b := testBackupper(t, cfg)
	b.now = func() time.Time { return time.Unix(0, 10) }
	first, err := b.BackupNow(ctx)
	if err != nil || first.PointID != 10 {
		t.Fatalf("first recovery point = %+v, %v", first, err)
	}

	prefix := graphPointPrefix(cfg.InstanceID)
	for _, name := range []string{
		prefix + graphPointID(100),
		prefix + "1000",
		graphPointPrefix("another-instance") + graphPointID(1000),
	} {
		if err := os.WriteFile(filepath.Join(cfg.Dir, name), []byte("invalid recovery point"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	next, err := b.BackupNow(ctx)
	if err != nil || next.PointID != 101 || next.RetentionError != nil {
		t.Fatalf("unlimited retention recovery point = %+v, %v", next, err)
	}
	points, err := b.graphPoints(ctx)
	if err != nil || len(points) != 3 || points[0].id != 101 || points[1].id != 100 || points[2].id != 10 {
		t.Fatalf("unlimited retention points = %+v, %v", points, err)
	}
}

func TestGraphStorePublicationAndRetentionOutcomes(t *testing.T) {
	for _, tc := range []struct {
		failure      string
		cleanupFails bool
		budgeted     bool
	}{
		{failure: "stage sync"},
		{failure: "stage sync", cleanupFails: true, budgeted: true},
		{failure: "stage cancellation", budgeted: true},
		{failure: "stage cancellation", cleanupFails: true, budgeted: true},
		{failure: "publication sync", budgeted: true},
		{failure: "prune"},
		{failure: "prune sync"},
		{failure: "retention cancellation"},
	} {
		name := tc.failure
		if tc.cleanupFails {
			name += " with cleanup failure"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cfg := testConfig(t.TempDir())
			cfg.Retain = 1
			b := testBackupper(t, cfg)
			var budget *scratch.VolumeBudget
			if tc.budgeted {
				budget = scratch.NewVolumeBudget(1 << 20)
				if err := b.graphStore.SetVolumeBudget(budget); err != nil {
					t.Fatal(err)
				}
			}
			old, err := b.BackupNow(ctx)
			if err != nil || old.PointID == 0 || budget.Observe().AccountedBytes != 0 {
				t.Fatalf("prepare recovery point: %+v, %v", old, err)
			}

			injected := errors.New("injected backup boundary failure")
			cleanupErr := errors.New("injected staging removal failure")
			backupCtx, cancelBackup := context.WithCancel(ctx)
			defer cancelBackup()
			realFS := b.fs
			newDirectorySyncs := 0
			var stage string
			var charge uint64
			b.fs.syncPointDir = func(path string) error {
				if path != cfg.Dir {
					stage = path
					charge = budget.Observe().AccountedBytes
					if tc.budgeted && charge == 0 {
						t.Error("private image lost its volume reservation before publication")
					}
					switch tc.failure {
					case "stage sync":
						return injected
					case "stage cancellation":
						err := realFS.syncPointDir(path)
						cancelBackup()
						return err
					}
				}
				if path == cfg.Dir {
					newDirectorySyncs++
					if (tc.failure == "publication sync" && newDirectorySyncs == 1) ||
						(tc.failure == "prune sync" && newDirectorySyncs == 2) {
						return injected
					}
					if tc.failure == "retention cancellation" && newDirectorySyncs == 1 {
						err := realFS.syncPointDir(path)
						cancelBackup()
						return err
					}
				}
				return realFS.syncPointDir(path)
			}
			stageRemovals := 0
			b.fs.removeStage = func(path string) error {
				stageRemovals++
				if stage == "" || path != stage || len(b.attempt) != 1 {
					t.Fatalf("cleanup of %q did not hold the exact stage %q under its attempt guard", path, stage)
				}
				if got := budget.Observe().AccountedBytes; got != charge {
					t.Errorf("cleanup released the charge before removal: got %d, want %d", got, charge)
				}
				if tc.cleanupFails {
					return cleanupErr
				}
				return realFS.removeStage(path)
			}
			if tc.failure == "prune" {
				b.fs.removePoint = func(string) error { return injected }
			}

			result, err := b.BackupNow(backupCtx)
			b.fs = realFS
			wantCharge := uint64(0)
			if tc.cleanupFails {
				wantCharge = charge
			}
			if got := budget.Observe().AccountedBytes; got != wantCharge {
				t.Fatalf("attempt ended with charge=%d, want %d", got, wantCharge)
			}
			points, listErr := b.graphPoints(ctx)
			if listErr != nil {
				t.Fatal(listErr)
			}
			switch tc.failure {
			case "stage sync", "stage cancellation":
				want := injected
				if tc.failure == "stage cancellation" {
					want = context.Canceled
				}
				if !errors.Is(err, want) || errors.Is(err, ErrPublicationUncertain) ||
					errors.Is(err, ErrStagingCleanup) != tc.cleanupFails || errors.Is(err, cleanupErr) != tc.cleanupFails ||
					result != (Stats{}) || len(points) != 1 || points[0].id != old.PointID {
					t.Fatalf("rejected backup returned %+v, %v, points %+v", result, err, points)
				}
				_, statErr := os.Lstat(stage)
				if stageRemovals != 1 || tc.cleanupFails && statErr != nil || !tc.cleanupFails && !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("rejected backup stage %q: removal attempts=%d, stat=%v", stage, stageRemovals, statErr)
				}
				if _, _, _, err := loadGraphPoint(ctx, filepath.Join(cfg.Dir, points[0].name), cfg.InstanceID, old.PointID, cfg.NamespaceFormat); err != nil {
					t.Fatalf("rejected backup damaged the prior point: %v", err)
				}
				if tc.cleanupFails {
					checkGraphStageRetry(t, b, stage, old.PointID, cleanupErr, budget, charge)
				}
				return
			case "publication sync":
				if !errors.Is(err, injected) || !errors.Is(err, ErrPublicationUncertain) ||
					result.RetentionError != nil || result.Bytes != 0 || len(points) != 2 {
					t.Fatalf("uncertain backup returned %+v, %v, points %+v", result, err, points)
				}
			default:
				wantPoints := 2
				wantErr := injected
				if tc.failure == "prune sync" {
					wantPoints = 1
				}
				if tc.failure == "retention cancellation" {
					wantErr = context.Canceled
				}
				if err != nil || !errors.Is(result.RetentionError, wantErr) || result.Bytes <= 0 ||
					result.Members != 2 || len(points) != wantPoints {
					t.Fatalf("published backup returned %+v, %v, points %+v", result, err, points)
				}
			}
			if stageRemovals != 0 || errors.Is(err, ErrStagingCleanup) || errors.Is(result.RetentionError, ErrStagingCleanup) {
				t.Fatalf("renamed point used staging cleanup: removals=%d, publication=%v, retention=%v", stageRemovals, err, result.RetentionError)
			}
			if result.PointID <= old.PointID || points[0].id != result.PointID {
				t.Fatalf("new recovery point ID missing: %+v, points %+v", result, points)
			}

			if err := b.RetryRetention(ctx); err != nil {
				t.Fatal(err)
			}
			points, err = b.graphPoints(ctx)
			if err != nil || len(points) != 1 || points[0].id != result.PointID {
				t.Fatalf("cleanup retry changed the published point: %+v, %v", points, err)
			}
			path := filepath.Join(cfg.Dir, points[0].name)
			if _, _, _, err := loadGraphPoint(ctx, path, cfg.InstanceID, result.PointID, cfg.NamespaceFormat); err != nil {
				t.Fatal("retained point cannot be verified", err)
			}
		})
	}
}

func checkGraphStageRetry(t *testing.T, b *Backupper, path string, previous uint64, failure error, budget *scratch.VolumeBudget, charge uint64) {
	t.Helper()
	realFS := b.fs
	removals := 0
	b.fs.removeStage = func(candidate string) error {
		if candidate != path {
			t.Fatalf("retry did not target the original stage: %q", candidate)
		}
		removals++
		return failure
	}
	refused := func(cause error) {
		t.Helper()
		got, err := b.BackupNow(t.Context())
		if got != (Stats{}) || !errors.Is(err, ErrStagingCleanup) ||
			(cause != nil && !errors.Is(err, cause)) || budget.Observe().AccountedBytes != charge {
			t.Fatalf("unresolved stage did not block new work: %+v/%v, reservation=%+v", got, err, budget.Observe())
		}
		points, err := b.graphPoints(t.Context())
		if err != nil || len(points) != 1 || points[0].id != previous {
			t.Fatalf("unresolved stage changed published points: %v/%v", points, err)
		}
	}
	refused(failure)
	// Neither loss of the name nor a replacement directory authorizes
	// releasing or removing the still-owned original image.
	moved := filepath.Join(b.cfg.Dir, "test-moved-stage")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	refused(nil)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	refused(nil)
	if err := os.Remove(path); err != nil {
		t.Fatalf("retry removed the replacement directory: %v", err)
	}
	if err := os.Rename(moved, path); err != nil {
		t.Fatal(err)
	}
	if removals != 1 {
		t.Fatalf("cleanup attempts against the original stage = %d, want 1", removals)
	}
	b.fs = realFS
	retry, err := b.BackupNow(t.Context())
	if err != nil || retry.PointID <= previous || retry.Members != 2 || budget.Observe().AccountedBytes != 0 {
		t.Fatalf("retry after original cleanup: %+v/%v, reservation=%+v", retry, err, budget.Observe())
	}
	entries, err := os.ReadDir(b.cfg.Dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != graphPointPrefix(b.cfg.InstanceID)+graphPointID(retry.PointID) {
		t.Fatalf("retry left unpublished output: %v/%v", entries, err)
	}
}

func TestGraphStoreRetentionAcrossScratchRuns(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig(t.TempDir())
	cfg.Retain = 0
	b := testBackupper(t, cfg)
	prefix := graphPointPrefix(cfg.InstanceID)
	name := func(id uint64) string { return prefix + graphPointID(id) }
	for _, id := range []uint64{10, 20, 30, 40, 50, 61} {
		b.now = func() time.Time { return time.Unix(0, int64(id)) }
		if stats, err := b.BackupNow(ctx); err != nil || stats.PointID != id {
			t.Fatalf("create recovery point %d = %+v, %v", id, stats, err)
		}
	}
	budget := scratch.NewVolumeBudget(1 << 20)
	if err := b.graphStore.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	foreignDir := filepath.Join(cfg.Dir, name(50))
	foreign, _, _, err := loadGraphPoint(ctx, foreignDir, cfg.InstanceID, 50, cfg.NamespaceFormat)
	if err != nil {
		t.Fatal(err)
	}
	foreign.Application.NodeID = hlc.NodeID{8}
	raw, err := marshalGraphCut(foreign)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreignDir, cutFile), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if witness, _, _, err := loadGraphPoint(ctx, foreignDir, cfg.InstanceID, 50, cfg.NamespaceFormat); err != nil || witness.Application.NodeID != foreign.Application.NodeID {
		t.Fatalf("verify foreign recovery point = %+v, %v", witness, err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Dir, name(60)), []byte("invalid recovery point"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.ApplyProduction(ProductionSnapshot{Generation: 1, Config: ProductionConfig{Enabled: true, Interval: time.Hour, Retain: 2}}); err != nil {
		t.Fatal(err)
	}

	entry := func(id uint64) os.DirEntry {
		t.Helper()
		info, err := os.Lstat(filepath.Join(cfg.Dir, name(id)))
		if err != nil {
			t.Fatal(err)
		}
		return fs.FileInfoToDirEntry(info)
	}
	// Put the real candidates on both sides of a spill using one accessible
	// malformed entry. The directory scanner still requests fixed-size pages.
	entries := []os.DirEntry{entry(10), entry(40)}
	malformed := entry(60)
	for range 4_096 {
		entries = append(entries, malformed)
	}
	entries = append(entries, entry(20), entry(50), entry(30), entry(61))
	fs := b.fs
	scans := 0
	b.fs.openDir = func(string) (receiptBackupReadDir, error) {
		scans++
		return &receiptBackupStaticReadDir{entries: entries}, nil
	}
	interrupted := errors.New("retention interrupted")
	var removed []string
	b.fs.removePoint = func(path string) error {
		removed = append(removed, filepath.Base(path))
		if budget.Observe().AccountedBytes == 0 {
			t.Error("retention lost custody of the spilled catalog")
		}
		if filepath.Base(path) == name(20) {
			return interrupted
		}
		return fs.removePoint(path)
	}
	err = b.RetryRetention(ctx)
	if !errors.Is(err, interrupted) || scans != 1 ||
		!slices.Equal(removed, []string{name(30), name(20)}) || budget.Observe() != (scratch.VolumeObservation{}) {
		t.Fatalf("retention across runs = %v, scans %d, removals %v", err, scans, removed)
	}
	if _, err := os.Stat(filepath.Join(cfg.Dir, name(10))); err != nil {
		t.Fatalf("retention continued after its first failure: %v", err)
	}
	b.fs = fs
	if err := b.RetryRetention(ctx); err != nil {
		t.Fatal(err)
	}
	points, err := b.graphPoints(ctx)
	var ids []uint64
	for _, point := range points {
		ids = append(ids, point.id)
	}
	if err != nil || !slices.Equal(ids, []uint64{61, 60, 50, 40}) {
		t.Fatalf("retained points after retry = %v, %v", ids, err)
	}
}

func TestGraphStoreRetentionSpillSharesImageVolume(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig(t.TempDir())
	cfg.NamespaceFormat, cfg.Retain = keyspace.Version, 0
	graphDir := filepath.Join(t.TempDir(), "graph")
	node, foreign := hlc.NodeID{7}, hlc.NodeID{8}
	open := func(dir string, id hlc.NodeID, budget *scratch.VolumeBudget) (*Backupper, func() error) {
		t.Helper()
		rt, err := dataruntime.OpenGraphDatabase(ctx, dir, id, graphcache.NewGraphCache[string, *pb.Vertex](0),
			mutationlog.Options{Capacity: 8}, cfg.NamespaceFormat)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		if err := rt.GraphStore().SetVolumeBudget(budget); err != nil {
			t.Fatal(err)
		}
		b := NewGraphStore(rt, cfg, nil, nil)
		b.now = func() time.Time { return time.Unix(0, 1) }
		return b, rt.Close
	}
	publish := func(b *Backupper, id int64) {
		t.Helper()
		b.now = func() time.Time { return time.Unix(0, id) }
		if stats, err := b.BackupNow(ctx); err != nil || stats.PointID != uint64(id) || stats.RetentionError != nil {
			t.Fatalf("create recovery point %d = %+v/%v", id, stats, err)
		}
	}
	pointPath := func(id uint64) string {
		return filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(id))
	}
	verify := func(t *testing.T, id uint64, owner hlc.NodeID) []byte {
		t.Helper()
		cut, raw, _, err := loadGraphPoint(ctx, pointPath(id), cfg.InstanceID, id, cfg.NamespaceFormat)
		if err != nil || cut.Application.NodeID != owner {
			t.Fatalf("verify point %d for %x: %+v/%v", id, owner, cut, err)
		}
		return raw
	}
	const resident, firstInvalid = 4096, 100
	const lastInvalid = firstInvalid + resident - 4
	addInvalid := func(id uint64) {
		t.Helper()
		if err := os.WriteFile(pointPath(id), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	probe := scratch.NewVolumeBudget(4 << 20)
	b, closeGraph := open(graphDir, node, probe)
	if _, err := b.svc.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "image", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte("x"), 256<<10)},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{10, 20, 30} {
		publish(b, id)
	}
	other, closeOther := open(filepath.Join(t.TempDir(), "foreign"), foreign, nil)
	publish(other, 50)
	if err := closeOther(); err != nil {
		t.Fatal(err)
	}
	prior, foreignCut := verify(t, 30, node), verify(t, 50, foreign)
	for id := uint64(firstInvalid); id < lastInvalid; id++ {
		addInvalid(id)
	}

	// Measure the allocation unit on the same filesystem as both stages.
	dir, err := os.Open(cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := probe.Reserve(ctx, dir, 1, 1)
	if err != nil {
		t.Fatal(errors.Join(err, dir.Close()))
	}
	block := probe.Observe().AccountedBytes / 3
	unit.Release()
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	charge := func(payload uint64) uint64 { return ((payload+block-1)/block + 2) * block }
	imageCharge := func(t *testing.T, path string) uint64 {
		t.Helper()
		size, err := graphPointBytes(ctx, filepath.Join(path, nativeImage))
		if err != nil || size == 0 {
			t.Fatalf("copied image size = %d, %v", size, err)
		}
		return charge(uint64(size) + maxGraphCutBytes)
	}
	cfg.Retain = 2
	if err := b.ApplyProduction(ProductionSnapshot{Generation: 1, Config: ProductionConfig{
		Enabled: true, Interval: time.Hour, Retain: cfg.Retain,
	}}); err != nil {
		t.Fatal(err)
	}
	b.now = func() time.Time { return time.Unix(0, 1) }
	stop := errors.New("resident image observed")
	var image uint64
	realFS := b.fs
	b.fs.syncPointDir = func(path string) error {
		if path != cfg.Dir {
			image = imageCharge(t, path)
			if got := probe.Observe().AccountedBytes; got != image {
				t.Errorf("resident catalog acquired a lease or image charge drifted: got %d, want image only %d", got, image)
			}
			return stop
		}
		return realFS.syncPointDir(path)
	}
	if stats, err := b.BackupNow(ctx); stats != (Stats{}) || !errors.Is(err, stop) || image == 0 ||
		probe.Observe() != (scratch.VolumeObservation{}) {
		t.Fatalf("resident image control = %+v/%v, volume=%+v", stats, err, probe.Observe())
	}
	if err := closeGraph(); err != nil {
		t.Fatal(err)
	}
	addInvalid(lastInvalid)

	const rowBytes = 8 + 8 + 13 // complement ID, unique ordinal and RowRun framing
	const pointID = lastInvalid + 1
	catalog := charge((resident + 1) * rowBytes)
	merge := charge(resident*rowBytes) + charge(rowBytes) + catalog
	tight := catalog + image - 1
	if merge > tight || image > tight {
		t.Fatalf("catalog and image must each fit the refusal allowance: merge=%d image=%d max=%d", merge, image, tight)
	}
	t.Logf("same-filesystem charges: image=%d sealed catalog=%d exact cap=%d insufficient cap=%d", image, catalog, tight+1, tight)
	for _, tc := range []struct {
		name string
		max  uint64
	}{
		{"one byte short", tight},
		{"exact combined allowance", tight + 1},
	} {
		if !t.Run(tc.name, func(t *testing.T) {
			budget := scratch.NewVolumeBudget(tc.max)
			b, done := open(graphDir, node, budget)
			defer func() {
				if err := done(); err != nil {
					t.Error(err)
				}
			}()
			realFS := b.fs
			scans := 0
			b.fs.openDir = func(path string) (receiptBackupReadDir, error) {
				scans++
				return realFS.openDir(path)
			}
			var copying, cleanup uint64
			b.fs.syncPointDir = func(path string) error {
				if path != cfg.Dir {
					copying = budget.Observe().AccountedBytes
					if size := imageCharge(t, path); size != image {
						t.Errorf("unchanged cut changed its image charge: %d, want %d", size, image)
					}
				}
				return realFS.syncPointDir(path)
			}
			var removed []string
			b.fs.removePoint = func(path string) error {
				removed = append(removed, path)
				if got := budget.Observe().AccountedBytes; got != catalog {
					t.Errorf("retention after image handoff accounted %d, want catalog %d", got, catalog)
				}
				return realFS.removePoint(path)
			}
			b.fs.removeStage = func(path string) error {
				cleanup = budget.Observe().AccountedBytes
				if tc.max == tight {
					if entries, err := os.ReadDir(path); err != nil || len(entries) != 0 {
						t.Errorf("underfit wrote into its private stage: %v, %v", entries, err)
					}
				}
				return realFS.removeStage(path)
			}
			stats, err := b.BackupNow(ctx)
			if scans != 1 || b.stage != nil || len(b.attempt) != 0 {
				t.Fatalf("backup scans=%d stage=%v active attempts=%d", scans, b.stage, len(b.attempt))
			}
			if tc.max == tight {
				if !errors.Is(err, scratch.ErrVolumeBudget) || stats != (Stats{}) || copying != 0 ||
					cleanup != catalog || len(removed) != 0 || budget.Observe() != (scratch.VolumeObservation{Refusals: 1}) {
					t.Fatalf("copy with unmetered catalog or incomplete refusal: %+v/%v, copied=%d cleanup=%d pruned=%v",
						stats, err, copying, cleanup, removed)
				}
				if _, err := os.Lstat(pointPath(pointID)); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("refused copy selected point %d: %v", pointID, err)
				}
				verify(t, 10, node)
				verify(t, 20, node)
				retentionCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				var beforeCancel uint64
				b.fs.syncPointDir = func(path string) error {
					err := realFS.syncPointDir(path)
					beforeCancel = budget.Observe().AccountedBytes
					cancel()
					return err
				}
				if err := b.RetryRetention(retentionCtx); !errors.Is(err, context.Canceled) ||
					beforeCancel != charge(resident*rowBytes) || scans != 2 || len(removed) != 0 ||
					budget.Observe() != (scratch.VolumeObservation{Refusals: 1}) {
					t.Fatalf("canceled retention held %d then %+v, scanned %d times, pruned %v: %v",
						beforeCancel, budget.Observe(), scans, removed, err)
				}
			} else {
				if err != nil || stats.PointID != pointID || stats.RetentionError != nil ||
					copying != tc.max || cleanup != 0 || !slices.Equal(removed, []string{pointPath(20), pointPath(10)}) ||
					budget.Observe() != (scratch.VolumeObservation{}) {
					t.Fatalf("shared-volume backup = %+v/%v, copied=%d cleanup=%d pruned=%v volume=%+v",
						stats, err, copying, cleanup, removed, budget.Observe())
				}
				verify(t, pointID, node)
			}
			if !bytes.Equal(verify(t, 30, node), prior) || !bytes.Equal(verify(t, 50, foreign), foreignCut) {
				t.Fatal("retention changed a protected point")
			}
			if info, err := os.Lstat(pointPath(lastInvalid)); err != nil || !info.Mode().IsRegular() {
				t.Fatalf("retention removed the malformed canonical point: %v/%v", info, err)
			}
		}) {
			return
		}
	}
}

func TestCollectGraphPointKeysDistinguishesMissingDirectoryAndScratch(t *testing.T) {
	cfg := testConfig(t.TempDir())
	b := testBackupper(t, cfg)
	point := filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(10))
	if err := os.Mkdir(point, 0700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	b.fs.openDir = func(string) (receiptBackupReadDir, error) {
		return &receiptBackupStaticReadDir{entries: entries, readErr: os.ErrNotExist}, nil
	}
	latest, count, err := b.collectGraphPointKeys(t.Context(), func([]byte) error { return nil })
	if latest.id != 0 || count != 0 || err != nil {
		t.Fatalf("missing directory must discard the partial census: %+v, %d, %v", latest, count, err)
	}
	_, _, err = b.collectGraphPointKeys(t.Context(), func([]byte) error { return os.ErrNotExist })
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing scratch was swallowed: %v", err)
	}
}

func TestGraphStoreRecoveryPointPreservesVertexDeleteFloor(t *testing.T) {
	ctx := t.Context()
	node, peer := hlc.NodeID{7}, hlc.NodeID{8}
	const victim = "data:deleted"
	floorKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: victim}
	barrierKey := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: victim}
	cfg := Config{NamespaceFormat: keyspace.Version, Dir: t.TempDir(), InstanceID: "nodeA",
		Interval: time.Hour, Retain: 2, RestoreOnStart: true, RestoreRequired: true}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	start := func(db *graphstore.DB) (*dataruntime.ServingRuntime, *graphcache.GraphCache[string, *pb.Vertex]) {
		t.Helper()
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		stage, err := dataruntime.RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(errors.Join(err, db.Close()))
		}
		rt, err := dataruntime.NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16}, stage, cfg.NamespaceFormat)
		if err != nil {
			t.Fatal(errors.Join(err, db.Close()))
		}
		t.Cleanup(func() { _ = rt.Close() })
		return rt, graph
	}
	readFloor := func(db *graphstore.DB) (graphstore.Floor, uint64) {
		t.Helper()
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = view.Close() }()
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
		if err != nil || !found || floor.HLC == (hlc.Timestamp{}) {
			t.Fatalf("D4 floor = %+v, found=%t, err=%v", floor, found, err)
		}
		if barrier, found, err := rows.GetFloor(view.Snapshot, view.Generation, barrierKey); err != nil || found {
			t.Fatalf("D3 could independently block the stale Put: %+v, found=%t, err=%v", barrier, found, err)
		}
		oldest, certified, err := view.Rows().OldestVertexTombstoneDeadline(ctx)
		if err != nil || !certified || !oldest.Equal(floor.Expiration) {
			t.Fatalf("certified D4 deadline = %v, certified=%t, err=%v", oldest, certified, err)
		}
		revision, err := view.Rows().VertexTombstoneRevision(ctx)
		if err != nil || revision == 0 {
			t.Fatalf("D4 revision = %d, err=%v", revision, err)
		}
		return floor, revision
	}

	source, err := graphstore.Open(ctx, filepath.Join(t.TempDir(), "source"), node)
	if err != nil {
		t.Fatal(err)
	}
	donor, _ := start(source)
	svc := donor.Executor().WithTombstoneTTL(time.Hour)
	put := &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: victim, Value: &pb.Vertex_String_{String_: "original"}}}
	if _, err := svc.PutVertex(ctx, put); err != nil {
		t.Fatal(err)
	}
	deleted, err := svc.DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: victim})
	if err != nil || !deleted.GetExisted() {
		t.Fatalf("local Delete = %v, err=%v", deleted, err)
	}
	floor, revision := readFloor(source)
	if _, err := NewGraphStore(donor, cfg, nil, nil).BackupNow(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutVertex(ctx, put); err != nil {
		t.Fatalf("newer source Put after backup: %v", err)
	}

	target := filepath.Join(t.TempDir(), "restored")
	if err := RestoreGraphStoreOnStartup(ctx, target, node, cfg); err != nil {
		t.Fatal(err)
	}
	destination, err := graphstore.OpenExisting(ctx, target, node)
	if err != nil {
		t.Fatal(err)
	}
	restored, graph := start(destination)
	if got, gotRevision := readFloor(destination); got.HLC != floor.HLC || !got.Expiration.Equal(floor.Expiration) || gotRevision != revision {
		t.Fatalf("restored floor = %+v at D4 revision %d, want %+v at %d", got, gotRevision, floor, revision)
	}
	if stats := graph.CausalMetadataStats(); stats.VertexEntries != 1 || !stats.OldestVertexRetentionDeadline.Equal(floor.Expiration) {
		t.Fatalf("restored causal accounting = %+v", stats)
	}
	receive := restored.Executor()
	stale := &pb.Mutation{
		Origin: peer[:], Seq: 1, NamespaceFormat: cfg.NamespaceFormat,
		Hlc: &pb.HLCTimestamp{WallNs: floor.HLC.WallNs - 1, NodeId: peer[:]},
		Op:  &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: put}},
	}
	applyStale := func(executor *dataruntime.Executor) {
		t.Helper()
		if err := executor.ApplyMutation(ctx, stale); err != nil {
			t.Fatal(err)
		}
		if sequence, err := executor.CommittedOriginSequence(ctx, peer); err != nil || sequence != 1 {
			t.Fatalf("restored peer position = %d, err=%v", sequence, err)
		}
	}
	assertAbsent := func(executor *dataruntime.Executor) {
		t.Helper()
		got, err := executor.GetVertices(ctx, &pb.GetVerticesRequest{Keys: []string{victim}})
		if err != nil || len(got.GetVertices()) != 0 || len(got.GetMissing()) != 1 || got.GetMissing()[0] != victim {
			t.Fatalf("stale peer Put changed the restored graph: %v, err=%v", got, err)
		}
	}
	applyStale(receive)
	assertAbsent(receive)
	if err := restored.Close(); err != nil {
		t.Fatal(err)
	}
	destination, err = graphstore.OpenExisting(ctx, target, node)
	if err != nil {
		t.Fatal(err)
	}
	reopened, _ := start(destination)
	if sequence, err := reopened.Executor().CommittedOriginSequence(ctx, peer); err != nil || sequence != 1 {
		t.Fatalf("reopened peer position = %d, err=%v", sequence, err)
	}
	applyStale(reopened.Executor())
	assertAbsent(reopened.Executor())
	if got, gotRevision := readFloor(destination); got.HLC != floor.HLC || !got.Expiration.Equal(floor.Expiration) || gotRevision != revision {
		t.Fatalf("reopened floor = %+v at D4 revision %d, want %+v at %d", got, gotRevision, floor, revision)
	}
}

func TestGraphPointBytesCountsMultiBatchNativeImage(t *testing.T) {
	ctx := t.Context()
	point := t.TempDir()
	image := filepath.Join(point, nativeImage)
	if err := os.Mkdir(image, 0700); err != nil {
		t.Fatal(err)
	}
	cut := []byte("fake cut for the byte census")
	if err := os.WriteFile(filepath.Join(point, cutFile), cut, 0600); err != nil {
		t.Fatal(err)
	}
	want := int64(len(cut))
	for i := range 2*receiptBackupDirectoryReadBatch + 7 {
		data := make([]byte, i%17)
		if err := os.WriteFile(filepath.Join(image, fmt.Sprintf("file-%03d", i)), data, 0600); err != nil {
			t.Fatal(err)
		}
		want += int64(len(data))
	}
	if got, err := graphPointBytes(ctx, point); err != nil || got != want {
		t.Fatalf("graph recovery point bytes = %d, %v, want %d", got, err, want)
	}
	t.Run("no symbolic member traversal", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(point, cutFile), filepath.Join(image, "symbolic")); err != nil {
			t.Skipf("symbolic links unavailable: %v", err)
		}
		if _, err := graphPointBytes(t.Context(), point); err == nil {
			t.Fatal("the byte census accepted a symbolic member")
		}
	})
}

func TestLoadGraphPointRejectsExtraTopLevelMember(t *testing.T) {
	point := t.TempDir()
	for _, name := range []string{"extra", cutFile} {
		if err := os.WriteFile(filepath.Join(point, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(point, nativeImage), 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := loadGraphPoint(t.Context(), point, "test", 1, keyspace.Version); !errors.Is(err, errGraphPointMembers) {
		t.Fatalf("graph recovery point with extra member = %v, want %v", err, errGraphPointMembers)
	}
}
