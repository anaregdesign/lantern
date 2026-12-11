package backup

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

func TestRestoreGraphPointStageCleanup(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.NamespaceFormat = keyspace.Version
	b := testBackupper(t, cfg)
	node := b.graphStore.NodeID()
	type recoveryPoint struct {
		path   string
		cut    graphStoreCut
		digest [32]byte
	}
	backup := func(value string) recoveryPoint {
		t.Helper()
		_, err := b.svc.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: "data:key", Value: &pb.Vertex_String_{String_: value},
		}})
		if err != nil {
			t.Fatal(err)
		}
		stats, err := b.BackupNow(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(stats.PointID))
		cut, raw, _, err := loadGraphPoint(t.Context(), path, cfg.InstanceID, stats.PointID, cfg.NamespaceFormat)
		if err != nil {
			t.Fatal(err)
		}
		return recoveryPoint{path: path, cut: cut, digest: sha256.Sum256(raw)}
	}
	prior := backup("prior")
	refused := backup("newer")
	refused.cut.Rows[0] ^= 1
	raw, err := marshalGraphCut(refused.cut)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refused.path, cutFile), raw, 0600); err != nil {
		t.Fatal(err)
	}
	refused.digest = sha256.Sum256(raw)

	checkPrior := func(t *testing.T, target string) {
		t.Helper()
		db, err := graphstore.OpenExisting(t.Context(), target, node)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := db.Close(); err != nil {
				t.Errorf("close restored database: %v", err)
			}
		}()
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := view.Close(); err != nil {
				t.Errorf("close restored view: %v", err)
			}
		}()
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		row, found, err := rows.GetVertex(view.Snapshot, view.Generation, "data:key")
		if err != nil || !found || row.Value.GetString_() != "prior" || view.Snapshot.Sequence() != prior.cut.StorageSequence {
			t.Fatalf("rollback did not select the witnessed prior cut: %v, found=%t, seq=%d, err=%v", row, found, view.Snapshot.Sequence(), err)
		}
	}
	syncErr := errors.New("injected target parent sync failure")
	for _, tc := range []struct {
		name        string
		point       recoveryPoint
		afterRename bool
	}{
		{name: "verification refused", point: refused},
		{name: "target renamed before sync failure", point: prior, afterRename: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			target := filepath.Join(parent, "restored")
			unrelated := filepath.Join(parent, ".graph-restore-unrelated")
			if err := os.Mkdir(unrelated, 0700); err != nil {
				t.Fatal(err)
			}
			files := newReceiptBackupFS()
			var stage string
			files.removeStage = func(path string) error {
				if stage != "" || filepath.Dir(path) != parent || !strings.HasPrefix(filepath.Base(path), ".graph-restore-") || path == unrelated {
					t.Fatalf("removeStage attempted to remove unowned path %q", path)
				}
				stage = path
				_, err := os.Stat(filepath.Join(stage, nativeImage))
				if tc.afterRename && !errors.Is(err, fs.ErrNotExist) || !tc.afterRename && err != nil {
					t.Fatalf("staged image after rename=%t: %v", tc.afterRename, err)
				}
				return &os.PathError{Op: "remove", Path: path, Err: fs.ErrPermission}
			}
			syncs := 0
			files.syncPointDir = func(path string) error {
				syncs++
				if path != parent {
					t.Fatalf("synced %q instead of target parent %q", path, parent)
				}
				return syncErr
			}
			ctx := t.Context()
			err := restoreGraphPoint(ctx, tc.point.path, target, cfg.InstanceID, tc.point.cut.ID, cfg.NamespaceFormat, node, tc.point.digest, tarpstorage.Budgets{}, files)
			if tc.afterRename {
				if !errors.Is(err, ErrPublicationUncertain) || !errors.Is(err, syncErr) ||
					errors.Is(err, ErrStagingCleanup) || errors.Is(err, fs.ErrPermission) || syncs != 1 {
					t.Fatalf("renamed target returned %v after %d syncs", err, syncs)
				}
			} else {
				var cleanup *os.PathError
				if errors.Is(err, ErrPublicationUncertain) || !errors.Is(err, ErrStagingCleanup) || !errors.Is(err, fs.ErrPermission) ||
					!errors.As(err, &cleanup) || cleanup.Path != stage || !strings.Contains(err.Error(), "restored graph or service rows differ from source cut") || syncs != 0 {
					t.Fatalf("rejected restore lost its original error or cleanup failure: %v, syncs=%d", err, syncs)
				}
				if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("rejected restore changed target: %v", err)
				}
				if err := RestoreGraphStore(ctx, prior.path, target, cfg.InstanceID, node, prior.digest); err != nil {
					t.Fatalf("correct prior recovery point was not restorable: %v", err)
				}
			}
			if err := RestoreGraphStore(ctx, refused.path, target, cfg.InstanceID, node, refused.digest); !errors.Is(err, fs.ErrExist) || errors.Is(err, ErrPublicationUncertain) {
				t.Fatalf("restore was not refused for the existing target: %v", err)
			}
			checkPrior(t, target)
			for _, path := range []string{stage, unrelated} {
				if _, err := os.Stat(path); path == "" || err != nil {
					t.Fatalf("restore attempted another cleanup of %q: %v", path, err)
				}
			}
		})
	}
}
