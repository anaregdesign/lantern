package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func TestRestoreGraphPointRejectsInvalidVertexWithMatchingImageWitness(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.NamespaceFormat = keyspace.Version
	b := testBackupper(t, cfg)
	key := "data:invalid-value"
	raw, err := proto.MarshalOptions{Deterministic: true}.MarshalAppend([]byte{1},
		&pb.Vertex{Key: key, Value: &pb.Vertex_Nil{Nil: false}})
	if err != nil {
		t.Fatal(err)
	}
	// Model a physically valid image produced without Lantern's value check.
	rows, err := graphstore.NewRows(tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.graphStore.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, key, graphstore.Vertex[[]byte]{Value: raw})
	}); err != nil {
		t.Fatal(err)
	}
	stats, err := b.BackupNow(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(stats.PointID))
	_, witness, _, err := loadGraphPoint(t.Context(), source, cfg.InstanceID, stats.PointID, cfg.NamespaceFormat)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "destination")
	err = RestoreGraphStore(t.Context(), source, target, cfg.InstanceID, b.graphStore.NodeID(), sha256.Sum256(witness))
	if !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), "vertex nil marker must be true") {
		t.Fatalf("restore malformed Vertex: %v", err)
	}
	stage, err := graphRestoreStagePath(target)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{target, stage} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("invalid restore left destination member %s: %v", path, err)
		}
	}
}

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
			parent, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(parent, "restored")
			unrelated := filepath.Join(parent, ".graph-restore-unrelated")
			if err := os.Mkdir(unrelated, 0700); err != nil {
				t.Fatal(err)
			}
			files := newReceiptBackupFS()
			volume := scratch.NewVolumeBudget(64 << 20)
			var stage string
			var detachedCharge uint64
			files.removeStage = func(path string) error {
				if stage != "" || filepath.Dir(path) != parent || !strings.HasPrefix(filepath.Base(path), ".graph-restore-") || path == unrelated {
					t.Fatalf("removeStage attempted to remove unowned path %q", path)
				}
				stage = path
				_, err := os.Stat(filepath.Join(stage, nativeImage))
				if tc.afterRename && !errors.Is(err, fs.ErrNotExist) || !tc.afterRename && err != nil {
					t.Fatalf("staged image after rename=%t: %v", tc.afterRename, err)
				}
				detachedCharge = volume.Observe().AccountedBytes
				image := target
				if !tc.afterRename {
					image = filepath.Join(stage, nativeImage)
				}
				var payload uint64
				for _, member := range graphRestorePointBytes(t, image) {
					payload += uint64(member.size)
				}
				if payload == 0 || detachedCharge < payload {
					t.Errorf("restore charged %d bytes for %d staged image bytes before clearing its stage", detachedCharge, payload)
				}
				return &os.PathError{Op: "remove", Path: path, Err: fs.ErrPermission}
			}
			syncs := 0
			files.syncPointDir = func(path string) error {
				syncs++
				if path != parent {
					t.Fatalf("synced %q instead of target parent %q", path, parent)
				}
				if charge := volume.Observe().AccountedBytes; charge == 0 {
					t.Error("restore released its image charge before publication finished")
				}
				return syncErr
			}
			ctx := t.Context()
			err = restoreGraphPoint(ctx, tc.point.path, target, cfg.InstanceID, tc.point.cut.ID, cfg.NamespaceFormat, node, tc.point.digest, tarpstorage.Budgets{}, files, "", volume)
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
				if got := volume.Observe().AccountedBytes; got == 0 || got != detachedCharge {
					t.Fatalf("cleanup failure lost the exact detached image charge: got %d, want %d", got, detachedCharge)
				}
				if _, err := os.Stat(filepath.Join(stage, nativeImage)); err != nil {
					t.Fatalf("failed cleanup did not retain its exact staged image: %v", err)
				}
				if err := RestoreGraphStoreWithAuthorCustody(ctx, prior.path, target, cfg.InstanceID, node, prior.digest, tarpstorage.Budgets{}, "", volume); err != nil {
					t.Fatalf("correct prior recovery point was not restorable: %v", err)
				}
				if _, err := os.Lstat(stage); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("same-target retry retained the prior stage %q: %v", stage, err)
				}
			}
			if observed := volume.Observe(); observed.AccountedBytes != 0 {
				t.Fatalf("selected restore retained private workspace capacity: %+v", observed)
			}
			if err := RestoreGraphStore(ctx, refused.path, target, cfg.InstanceID, node, refused.digest); !errors.Is(err, fs.ErrExist) || errors.Is(err, ErrPublicationUncertain) {
				t.Fatalf("restore was not refused for the existing target: %v", err)
			}
			checkPrior(t, target)
			untouched := []string{unrelated}
			if tc.afterRename {
				untouched = append(untouched, stage)
			}
			for _, path := range untouched {
				if _, err := os.Stat(path); path == "" || err != nil {
					t.Fatalf("restore attempted another cleanup of %q: %v", path, err)
				}
			}
		})
	}
	t.Run("cold unowned stage", func(t *testing.T) {
		parent, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(parent, "restored")
		stage, err := graphRestoreStagePath(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(stage, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stage, "unowned-partial-image"), []byte("retained stage"), 0600); err != nil {
			t.Fatal(err)
		}
		original := graphRestorePointBytes(t, stage)
		volume := scratch.NewVolumeBudget(64 << 20)
		err = RestoreGraphStoreWithAuthorCustody(t.Context(), prior.path, target, cfg.InstanceID, node, prior.digest, tarpstorage.Budgets{}, "", volume)
		if !errors.Is(err, ErrStagingCleanup) || errors.Is(err, ErrPublicationUncertain) {
			t.Fatalf("an unowned same-target stage did not block restore: %v", err)
		}
		startup := cfg
		startup.Dir = filepath.Join(parent, "absent-catalog")
		startup.RestoreOnStart, startup.RestoreRequired = true, false
		err = RestoreGraphStoreOnStartupWithBudgets(t.Context(), target, node, startup, tarpstorage.Budgets{}, volume)
		if !errors.Is(err, ErrStagingCleanup) || errors.Is(err, ErrPublicationUncertain) {
			t.Fatalf("optional startup with no recovery point bypassed an unowned same-target stage: %v", err)
		}
		if names, err := os.ReadDir(parent); err != nil || len(names) != 1 || names[0].Name() != filepath.Base(stage) {
			t.Fatalf("restore created a target or another stage beside unowned work: %v %v", names, err)
		}
		if observed := volume.Observe(); observed != (scratch.VolumeObservation{}) {
			t.Fatalf("restore admitted work for an unowned stage: %+v", observed)
		}
		if actual := graphRestorePointBytes(t, stage); !maps.Equal(actual, original) {
			t.Fatal("restore changed the unowned stage")
		}
	})
}

const physicalBackupChildEnv = "LANTERN_TEST_PHYSICAL_BACKUP_REOPEN"

type physicalBackupReopen struct {
	Workspace string
	Cut       graphStoreCut
	Receipt   *physicalBackupReceipt
}

type physicalBackupReceipt struct {
	OriginalStatus   []byte
	PostCutOperation []byte
}

// TestGraphStorePhysicalBackupRestoreENOSPC runs only on an explicitly
// supplied disposable Linux ext4 mount. It does not mount or format a device.
func TestGraphStorePhysicalBackupRestoreENOSPC(t *testing.T) {
	testPhysicalBackupRestoreENOSPC(t, false)
}

func TestReceiptPhysicalBackupRestoreENOSPC(t *testing.T) {
	testPhysicalBackupRestoreENOSPC(t, true)
}

func testPhysicalBackupRestoreENOSPC(t *testing.T, receipt bool) {
	t.Helper()
	root := os.Getenv("LANTERN_TEST_PHYSICAL_ENOSPC_DIR")
	confirmation := os.Getenv("LANTERN_TEST_PHYSICAL_ENOSPC_CONFIRM")
	if root == "" && confirmation == "" {
		t.Skip("requires an explicitly supplied disposable ext4 filesystem")
	}
	if runtime.GOOS != "linux" || confirmation != "disposable-fs-only" || !filepath.IsAbs(root) || filepath.Clean(root) != root || filepath.Dir(root) == root {
		t.Fatal("supply a canonical Linux ext4 mount root and disposable-fs-only confirmation")
	}
	if canonical, err := filepath.EvalSymlinks(root); err != nil || canonical != root {
		t.Fatalf("disposable mount root must resolve to itself: %v", err)
	}
	device, size, _ := physicalBackupVolume(t, "--mountpoint", root, true)
	parent, _, _ := physicalBackupVolume(t, "--target", filepath.Dir(root), false)
	if device == parent || size == 0 || size > 256<<20 {
		t.Fatal("backup capacity test requires a separate ext4 device of at most 256 MiB")
	}
	if raw, child := os.LookupEnv(physicalBackupChildEnv); child {
		verifyPhysicalBackupReopen(t, root, device, raw, receipt)
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "lost+found" || !entries[0].IsDir() {
		t.Fatalf("backup capacity test requires a fresh ext4 mount: %v", err)
	}
	workspace, err := os.MkdirTemp(root, "lantern-backup-enospc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(workspace); err != nil {
			t.Error(err)
		}
	})
	t.Logf("disposable ext4 device=%s size=%d", device, size)

	ctx := t.Context()
	cfg := testConfig(filepath.Join(workspace, "archive"))
	cfg.NamespaceFormat, cfg.Retain = keyspace.Version, 1
	var b *Backupper
	var put func(byte)
	var receiptOracle *physicalBackupReceipt
	if receipt {
		b, put, receiptOracle = seedPhysicalReceiptBackup(t, cfg)
	} else {
		b = testBackupper(t, cfg)
		put = func(value byte) {
			t.Helper()
			vertex := physicalBackupVertex(value)
			vertex.Key = "data:" + vertex.Key
			if _, err := b.svc.PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil {
				t.Fatal(err)
			}
		}
	}
	node := b.graphStore.NodeID()
	point := func(id uint64) (string, graphStoreCut, [32]byte) {
		t.Helper()
		path := filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(id))
		cut, raw, _, err := loadGraphPoint(ctx, path, cfg.InstanceID, id, cfg.NamespaceFormat)
		if err != nil {
			t.Fatal(err)
		}
		return path, cut, sha256.Sum256(raw)
	}
	put(0x3a)
	first, err := b.BackupNow(ctx)
	if err != nil || first.PointID == 0 || first.Bytes < 256<<10 {
		t.Fatalf("initial recovery point = %+v, %v", first, err)
	}
	priorPath, priorCut, priorDigest := point(first.PointID)
	put(0xb4)
	currentRevision := b.graphStore.CommittedRevision()
	currentApplication := physicalBackupApplication(t, b.graphStore, cfg.NamespaceFormat)
	if receipt && (priorCut.Application.ReceiptCount != 1 || currentApplication.ReceiptCount != 2 ||
		priorCut.Application.ReceiptEpoch != physicalBackupReceiptEpoch || priorCut.Application.ReceiptGeneration == ([16]byte{}) ||
		priorCut.Application.ReceiptHighWaterMillis <= 0 || currentApplication.ReceiptDigest == priorCut.Application.ReceiptDigest) {
		t.Fatalf("receipt recovery points lack their exact seeded state: prior=%+v source=%+v", priorCut.Application, currentApplication)
	}
	target := filepath.Join(workspace, "restored")
	sourceFiles := graphRestorePointBytes(t, priorPath)
	const volumeCap = 32 << 20
	volume := scratch.NewVolumeBudget(volumeCap)
	restore := func() error {
		return RestoreGraphStoreWithAuthorCustody(ctx, priorPath, target, cfg.InstanceID, node, priorDigest, tarpstorage.Budgets{}, "", volume)
	}
	competing := occupyGraphRestoreVolume(t, workspace, volume, volumeCap)
	if err := restore(); !errors.Is(err, scratch.ErrVolumeBudget) || errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("restore did not refuse the fully charged shared scratch volume: %v", err)
	}
	refusals := uint64(1)
	if !receipt {
		startup := cfg
		startup.RestoreOnStart, startup.RestoreRequired = true, true
		if err := RestoreGraphStoreOnStartupWithBudgets(ctx, target, node, startup, tarpstorage.Budgets{}, volume); !errors.Is(err, scratch.ErrVolumeBudget) {
			t.Fatalf("automatic GraphOnly startup bypassed the shared scratch volume: %v", err)
		}
		refusals++
	}
	if observed := volume.Observe(); observed.AccountedBytes != volumeCap || observed.Refusals != refusals {
		t.Fatalf("shared capacity refusal changed the competing lease or its accounting: %+v", observed)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shared capacity refusal created a target: %v", err)
	}
	if names, err := os.ReadDir(workspace); err != nil || len(names) != 1 || names[0].Name() != "archive" {
		t.Fatalf("shared capacity refusal retained staging files: %v %v", names, err)
	}
	if actual := graphRestorePointBytes(t, priorPath); !maps.Equal(actual, sourceFiles) {
		t.Fatal("shared capacity refusal changed the exact exported source")
	}
	competing.Release()
	t.Logf("production Restore refused a full %d-byte shared workspace before native publication", volumeCap)

	release := exhaustPhysicalBackupVolume(t, workspace, root, size)
	refused, err := b.BackupNow(ctx)
	requirePhysicalBackupENOSPC(t, err, "backup", "copy", filepath.Join(cfg.Dir, ".graph-backup-"))
	if refused.PointID != 0 || b.stage != nil || b.graphStore.CommittedRevision() != currentRevision ||
		physicalBackupApplication(t, b.graphStore, cfg.NamespaceFormat) != currentApplication {
		t.Fatalf("refused Backup published, retained work or changed the source cut: %+v", refused)
	}
	if names, err := os.ReadDir(cfg.Dir); err != nil || len(names) != 1 || names[0].Name() != filepath.Base(priorPath) {
		t.Fatalf("refused Backup altered the recovery catalog: %v %v", names, err)
	}
	err = restore()
	requirePhysicalBackupENOSPC(t, err, "restore", "validation/copy", filepath.Join(workspace, ".graph-restore-"))
	if observed := volume.Observe(); observed.AccountedBytes != 0 || observed.Refusals != refusals {
		t.Fatalf("kernel ENOSPC did not unwind the admitted workspace: %+v", observed)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused Restore created a target: %v", err)
	}
	if names, err := os.ReadDir(workspace); err != nil || len(names) != 2 || names[0].Name() != "archive" || names[1].Name() != "filler" {
		t.Fatalf("refused Restore retained staging files: %v %v", names, err)
	}
	if _, cut, digest := point(first.PointID); cut != priorCut || digest != priorDigest {
		t.Fatal("capacity refusal changed the prior recovery point")
	}
	if actual := graphRestorePointBytes(t, priorPath); !maps.Equal(actual, sourceFiles) {
		t.Fatal("kernel ENOSPC changed the exact exported source")
	}
	release()

	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if observed := volume.Observe(); observed.AccountedBytes != 0 || observed.Refusals != refusals {
		t.Fatalf("successful restore did not settle its workspace accounting: %+v", observed)
	}
	if actual := graphRestorePointBytes(t, priorPath); !maps.Equal(actual, sourceFiles) {
		t.Fatal("successful restore changed the exact exported source")
	}
	assertPhysicalBackupReopen(t, physicalBackupReopen{Workspace: filepath.Base(workspace), Cut: priorCut, Receipt: receiptOracle})
	next, err := b.BackupNow(ctx)
	if err != nil || next.PointID <= first.PointID || next.RetentionError != nil {
		t.Fatalf("Backup retry = %+v %v", next, err)
	}
	_, updated, _ := point(next.PointID)
	if updated.Revision != currentRevision || updated.Rows == priorCut.Rows || updated.Application != currentApplication || updated.Application.LocalSeq != priorCut.Application.LocalSeq+1 {
		t.Fatalf("Backup retry did not bind the updated source cut: %+v", updated)
	}
	if _, err := os.Lstat(priorPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed Backup did not apply retention: %v", err)
	}
}

func occupyGraphRestoreVolume(t *testing.T, workspace string, volume *scratch.VolumeBudget, capacity uint64) *scratch.VolumeLease {
	t.Helper()
	anchor, err := os.Open(workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = anchor.Close() })
	connection, err := anchor.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	lease, err := volume.ReserveConnection(t.Context(), connection, capacity, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Release)
	return lease
}

type graphRestorePointMember struct {
	mode   fs.FileMode
	size   int64
	digest [sha256.Size]byte
}

func graphRestorePointBytes(t *testing.T, directory string) map[string]graphRestorePointMember {
	t.Helper()
	members := make(map[string]graphRestorePointMember)
	if err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		member := graphRestorePointMember{mode: info.Mode()}
		if !entry.IsDir() {
			if !info.Mode().IsRegular() {
				return errors.New("unexpected non-regular member in exported point")
			}
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			digest := sha256.New()
			member.size, err = io.Copy(digest, file)
			if err := errors.Join(err, file.Close()); err != nil {
				return err
			}
			digest.Sum(member.digest[:0])
		}
		members[name] = member
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return members
}

func physicalBackupVolume(t *testing.T, selector, path string, ext4 bool) (device string, size, available int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "findmnt", "--noheadings", "--raw", "--bytes", selector, path, "--output", "FSTYPE,FSROOT,MAJ:MIN,SIZE,AVAIL")
	output, err := cmd.CombinedOutput()
	fields := strings.Fields(string(output))
	if err != nil || len(fields) != 5 || ext4 && (fields[0] != "ext4" || fields[1] != "/") {
		t.Fatalf("inspect test filesystem: %v %s", err, output)
	}
	size, sizeErr := strconv.ParseInt(fields[3], 10, 64)
	available, availableErr := strconv.ParseInt(fields[4], 10, 64)
	if err := errors.Join(sizeErr, availableErr); err != nil || size < 0 || available < 0 {
		t.Fatalf("invalid test filesystem capacity: %v %s", err, output)
	}
	return fields[2], size, available
}

func exhaustPhysicalBackupVolume(t *testing.T, workspace, root string, maxBytes int64) func() {
	t.Helper()
	path := filepath.Join(workspace, "filler")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	buffer := bytes.Repeat([]byte{0x96}, 1<<20)
	chunk := int64(len(buffer))
	var written int64
	for attempt := 0; attempt < 1024 && written < maxBytes; attempt++ {
		n, err := file.Write(buffer[:min(chunk, maxBytes-written)])
		written += int64(n)
		if err == nil {
			err = file.Sync()
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("filler failed before kernel ENOSPC: %v", err)
		}
		if chunk > 1024 {
			chunk = 1024
			continue
		}
		const copyHeadroom = 32 << 10
		if _, _, available := physicalBackupVolume(t, "--mountpoint", root, true); available != 0 || written <= copyHeadroom {
			t.Fatalf("kernel filler ENOSPC at bytes=%d with available=%d", written, available)
		}
		// Keep room for private directories and headers while refusing the DATA copy.
		if err := errors.Join(file.Truncate(written-copyHeadroom), file.Sync(), file.Close()); err != nil {
			t.Fatal(err)
		}
		if _, _, available := physicalBackupVolume(t, "--mountpoint", root, true); available <= 0 || available > copyHeadroom {
			t.Fatalf("staging headroom = %d bytes", available)
		} else {
			t.Logf("kernel filler ENOSPC after %d bytes, then %d bytes available for private staging", written, available)
		}
		return func() {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Fatal("bounded filler did not observe kernel ENOSPC")
	return nil
}

func requirePhysicalBackupENOSPC(t *testing.T, err error, operation, phase, stagePrefix string) {
	t.Helper()
	var tarpErr *tarp.OpError
	var pathErr *os.PathError
	if !errors.Is(err, syscall.ENOSPC) || errors.Is(err, ErrPublicationUncertain) || errors.Is(err, ErrStagingCleanup) ||
		!errors.As(err, &tarpErr) || tarpErr.Operation != operation || tarpErr.Phase != phase || tarpErr.Outcome != tarp.NotApplied ||
		!errors.As(err, &pathErr) || pathErr.Op != "write" || !strings.HasPrefix(pathErr.Path, stagePrefix) {
		t.Fatalf("expected a kernel ENOSPC during %s DATA staging: %v", operation, err)
	}
	t.Logf("kernel ENOSPC during %s phase=%s outcome=%s", operation, phase, tarpErr.Outcome)
}

func assertPhysicalBackupReopen(t *testing.T, expected physicalBackupReopen) {
	t.Helper()
	oracle, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	cmd.Env = append(os.Environ(), physicalBackupChildEnv+"="+string(oracle))
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restored cut failed to reopen in a new process: %v\n%s", err, output)
	}
	t.Logf("restored cut reopened in PID %d:\n%s", cmd.ProcessState.Pid(), output)
}

func verifyPhysicalBackupReopen(t *testing.T, root, device, oracle string, receipt bool) {
	t.Helper()
	var expected physicalBackupReopen
	if len(oracle) > maxGraphCutBytes || json.Unmarshal([]byte(oracle), &expected) != nil ||
		!strings.HasPrefix(expected.Workspace, "lantern-backup-enospc-") || filepath.Base(expected.Workspace) != expected.Workspace ||
		receipt != (expected.Receipt != nil) {
		t.Fatal("invalid Backup test reopening witness")
	}
	target := filepath.Join(root, expected.Workspace, "restored")
	if canonical, err := filepath.EvalSymlinks(target); err != nil || canonical != target {
		t.Fatalf("restored test target must resolve to itself: %v", err)
	}
	if actual, _, _ := physicalBackupVolume(t, "--target", target, true); actual != device {
		t.Fatal("restored test target is outside the disposable device")
	}
	db, err := graphstore.OpenExisting(t.Context(), target, expected.Cut.Application.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(checkRestoredGraph(t.Context(), db, expected.Cut), db.Close()); err != nil {
		t.Fatal(err)
	}
	if receipt {
		verifyPhysicalReceiptReopen(t, target, expected)
	}
}

var physicalBackupReceiptEpoch = mutationreceipt.Epoch{0x76}

const physicalBackupValueKey = "backup-capacity"

func physicalBackupVertex(value byte) *pb.Vertex {
	return &pb.Vertex{Key: physicalBackupValueKey, Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{value}, 256<<10)}}
}

func physicalBackupApplication(t *testing.T, db *graphstore.DB, namespace string) dataruntime.TarpBackupWitness {
	t.Helper()
	var application dataruntime.TarpBackupWitness
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		var err error
		application, err = dataruntime.ReadTarpBackupWitness(t.Context(), db.NodeID(), view.Generation, view.Snapshot, namespace)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return application
}

func openPhysicalReceiptBackupRuntime(t *testing.T, path string, node hlc.NodeID, fresh bool) *dataruntime.ServingRuntime {
	t.Helper()
	ctx := t.Context()
	cfg := dataruntime.ReceiptDatabaseConfig{
		Path: path, NodeID: node, NamespaceFormat: keyspace.Version,
		Receipt: mutationreceipt.Config{Epoch: physicalBackupReceiptEpoch, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20},
		Log:     mutationlog.Options{Capacity: 16}, BaselineCodec: ReceiptBaselineCodec{},
		ConfigureGraph: func(*graphcache.GraphCache[string, *pb.Vertex]) error { return nil },
	}
	open := graphstore.OpenExisting
	if fresh {
		open = graphstore.Open
	}
	db, err := open(ctx, path, node)
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graph.RetainDanglingEdgeHistory()
	stage, err := dataruntime.RestoreNamespacedReceiptStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	rt, err := dataruntime.NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, fresh)
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Error(err)
		}
	})
	executor, replication := rt.Executor().WithTombstoneTTL(2*time.Hour), rt.Replication()
	if err := rt.CertifyInstallation(executor, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.CertifyReceiptBackup(executor, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.ActivatePublicReceipts(executor, replication); err != nil {
		t.Fatal(err)
	}
	return rt
}

func seedPhysicalReceiptBackup(t *testing.T, cfg Config) (*Backupper, func(byte), *physicalBackupReceipt) {
	t.Helper()
	ctx := t.Context()
	rt := openPhysicalReceiptBackupRuntime(t, filepath.Join(t.TempDir(), "receipt-source"), hlc.NodeID{0x17}, true)
	public := rt.Executor().Public()
	capability, err := public.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !capability.GetEnabled() {
		t.Fatalf("receipt source unavailable: %v", err)
	}
	oracle := &physicalBackupReceipt{}
	put := func(value byte) {
		t.Helper()
		first := len(oracle.OriginalStatus) == 0
		group := mutationreceipt.GroupID{value, 1}
		id, err := mutationreceipt.NewID(physicalBackupReceiptEpoch, time.UnixMilli(int64(capability.GetServerNowUnixMs())), [24]byte{value, 2})
		if err != nil {
			t.Fatal(err)
		}
		response, err := public.PutVertices(ctx, &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{physicalBackupVertex(value)},
			IfAbsent: first,
			ReceiptContext: &pb.MutationReceiptContext{
				OperationIds: [][]byte{id.Bytes()}, LogicalCallId: group[:], Endpoint: capability.GetEndpoint(),
			},
		})
		if err != nil || len(response.GetOutcomes()) != 1 || response.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("seed receipt: %+v, %v", response, err)
		}
		status, err := public.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: id.Bytes()})
		if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			status.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("seed receipt recovery witness: %+v, %v", status, err)
		}
		if first {
			oracle.OriginalStatus, err = proto.Marshal(status.GetStatus())
			if err != nil {
				t.Fatal(err)
			}
		} else {
			oracle.PostCutOperation = id.Bytes()
		}
	}
	return NewGraphStore(rt, cfg, nil, nil), put, oracle
}

func verifyPhysicalReceiptReopen(t *testing.T, target string, expected physicalBackupReopen) {
	t.Helper()
	ctx := t.Context()
	cut := expected.Cut.Application
	rt := openPhysicalReceiptBackupRuntime(t, target, cut.NodeID, false)
	public := rt.Executor().Public()
	capability, err := public.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !capability.GetEnabled() || !bytes.Equal(capability.GetPolicy().GetDeploymentEpoch(), cut.ReceiptEpoch[:]) ||
		!bytes.Equal(capability.GetEndpoint().GetNodeId(), cut.NodeID[:]) || !bytes.Equal(capability.GetEndpoint().GetGeneration(), cut.ReceiptGeneration[:]) ||
		capability.GetServerNowUnixMs() < uint64(cut.ReceiptHighWaterMillis) {
		t.Fatalf("reopened receipt runtime lost selected endpoint or clock: %+v, %v", capability, err)
	}
	var original pb.ReceiptStatus
	if err := proto.Unmarshal(expected.Receipt.OriginalStatus, &original); err != nil {
		t.Fatal(err)
	}
	status, err := public.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: original.GetOperationId()})
	if err != nil || !proto.Equal(status.GetStatus(), &original) {
		t.Fatalf("original receipt changed across process reopen: got %v, want %v, err=%v", status.GetStatus(), &original, err)
	}
	status, err = public.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: expected.Receipt.PostCutOperation})
	if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
		t.Fatalf("restored point leaked a later receipt: %+v, %v", status, err)
	}
	vertex := physicalBackupVertex(0x3a)
	got, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: vertex.Key})
	if err != nil || !proto.Equal(got.GetVertex(), vertex) {
		t.Fatalf("restored point did not serve the original graph value: %v", err)
	}
	repeat, err := public.PutVertices(ctx, &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{vertex},
		IfAbsent: true,
		ReceiptContext: &pb.MutationReceiptContext{
			OperationIds: [][]byte{original.GetOperationId()}, LogicalCallId: original.GetReceipt().GetLogicalCallId(), Endpoint: capability.GetEndpoint(),
		},
	})
	if err != nil || len(repeat.GetOutcomes()) != 1 || repeat.GetOutcomes()[0] != original.GetReceipt().GetOriginalResult().GetPutVertexOutcome() {
		t.Fatalf("restored receipt retry did not return the exact original outcome: %+v, %v", repeat, err)
	}
	after := physicalBackupApplication(t, rt.GraphStore(), expected.Cut.Namespace)
	if after.LocalSeq != cut.LocalSeq || after.Digest != cut.Digest || after.ReceiptCount != cut.ReceiptCount ||
		after.ReceiptDigest != cut.ReceiptDigest || after.ReceiptRetiredDigest != cut.ReceiptRetiredDigest ||
		after.ReceiptBaselineDigest != cut.ReceiptBaselineDigest || after.ReceiptHighWaterMillis < cut.ReceiptHighWaterMillis {
		t.Fatalf("receipt retry changed the original graph/receipt history: got %+v, expected %+v", after, cut)
	}
	t.Logf("reopened exact Receipt cut: local_seq=%d receipt_count=%d clock_floor=%d", cut.LocalSeq, cut.ReceiptCount, cut.ReceiptHighWaterMillis)
}

func TestRestoreEnrolledOriginRequiresExactFrozenJournal(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	journalFile := filepath.Join(root, "custody")
	cfg := testConfig(t.TempDir())
	cfg.NamespaceFormat = keyspace.Version
	now := time.Now().UTC().Truncate(time.Second)
	operator := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	workload := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
	public := workload.Public().(ed25519.PublicKey)
	spki, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	domain := peerauth.Domain{Deployment: [16]byte{3}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{4}}
	member := peerauth.Member{ID: [16]byte{5}, Identity: "spiffe://recovery.test/author", SPKI: sha256.Sum256(spki), Origin: "https://localhost:16380"}
	manifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain,
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Minute), Members: []peerauth.Member{member}}
	roster, err := peerauth.SignManifest(manifest, operator)
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source")
	node, err := InitializeAuthorGraphStore(ctx, source, tarpstorage.Budgets{}, journalFile,
		authorcustody.Identity{Domain: domain.Digest(), Member: member.ID, Key: [32]byte(public)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	db, err := graphstore.OpenExisting(ctx, source, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	identity := authorcustody.Identity{Domain: domain.Digest(), Member: member.ID, Origin: node, Key: [32]byte(public)}
	owner, err := authorcustody.Open(journalFile, identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	readCut := func() authorcustody.Cut {
		t.Helper()
		var cut authorcustody.Cut
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			var err error
			cut, err = dataruntime.ReadAuthorCustodyCut(ctx, view, keyspace.Version, true)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return cut
	}
	author, err := historycoverage.BindAuthor(manifest.Cohort(), member, node, public)
	if err != nil {
		t.Fatal(err)
	}
	genesis, err := historycoverage.EmptyGenesisCut(pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, node, historycoverage.ReceiptEpochPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	certificate := historycoverage.Certificate{
		Domain: domain.Digest(), Epoch: 1, ActiveRoster: historycoverage.RosterDigest(roster),
		Starts: now.Add(-time.Second).UnixNano(), Ends: now.Add(time.Minute).UnixNano(), Donor: member.ID, Cut: genesis,
		Authors: []historycoverage.Author{{Binding: author, FirstSeq: 1}},
	}
	body, err := certificate.DonorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(certificate.DonorSignature[:], ed25519.Sign(workload, body))
	body, err = certificate.OperatorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(certificate.OperatorSignature[:], ed25519.Sign(operator, body))
	raw, err := certificate.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	selected := dataruntime.AuthorCoverageSelection{Certificate: raw, Roster: roster}
	verified, err := dataruntime.SelectAuthorGenesis(ctx, db, owner, keyspace.Version, selected, domain,
		operator.Public().(ed25519.PublicKey), func() (time.Time, time.Time, error) { return now, now, nil })
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graph.RetainDanglingEdgeHistory()
	stage, err := dataruntime.RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dataruntime.NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, mutationlog.Options{Capacity: 16},
		stage, keyspace.Version, &dataruntime.AuthorCustodyRuntime{
			Owner: owner, Coverage: verified,
			Authorize: func(_ context.Context, epoch authorcustody.Epoch) error {
				return dataruntime.CheckAuthorCoverageEpoch(verified, identity, epoch)
			},
			SignOriginal: func(_ context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
				return verified.SignOriginal(workload, original, epoch.Cohort, now, now)
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	runtime.RequireManagedGraphProjection()
	if err := runtime.CertifyStartupInstallation(runtime.Executor(), runtime.Replication(), 0); err != nil {
		t.Fatal(err)
	}
	b := NewGraphStore(runtime, cfg, nil, nil)
	capture := func(at time.Time) (string, [32]byte) {
		t.Helper()
		b.now = func() time.Time { return at }
		point, err := b.BackupNow(ctx)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(point.PointID))
		_, raw, _, err := loadGraphPoint(ctx, path, cfg.InstanceID, point.PointID, keyspace.Version)
		if err != nil {
			t.Fatal(err)
		}
		return path, sha256.Sum256(raw)
	}
	older, olderDigest := capture(now)
	if _, err := runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: "enrolled-backup", Value: &pb.Vertex_Int64{Int64: 42}},
	}); err != nil {
		t.Fatal(err)
	}
	frozen, frozenDigest := capture(now.Add(time.Second))
	state, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	transition := historycoverage.Transition{Domain: domain.Digest(), PreviousEpoch: state.Epoch.Number, Epoch: 2,
		PreviousCertificate: state.Epoch.Certificate, PredecessorRoster: state.Epoch.Roster,
		ActiveRoster: [32]byte{6}, Starts: now.UnixNano(), Ends: now.Add(time.Minute).UnixNano(), Donor: member.ID}
	frozenCut := readCut()
	if frozenCut.Origin.LastSeq != 1 || frozenCut.Original == ([32]byte{}) {
		t.Fatalf("backup source lost its accepted Original: %+v", frozenCut)
	}
	if _, err := owner.Freeze(state.Epoch, frozenCut, transition, workload); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	frozenJournal, err := os.ReadFile(journalFile)
	if err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(root, "restored")
	const capacity = 32 << 20
	volume := scratch.NewVolumeBudget(capacity)
	restore := func() error {
		return RestoreGraphStoreWithAuthorCustody(ctx, frozen, target, cfg.InstanceID, node, frozenDigest, tarpstorage.Budgets{}, journalFile, volume)
	}
	competing := occupyGraphRestoreVolume(t, root, volume, capacity)
	if err := restore(); !errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("enrolled restore did not honor shared volume admission: %v", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("capacity-refused enrolled restore selected a target: %v", err)
	}
	competing.Release()
	for _, test := range []struct {
		name string
		run  func() error
	}{
		{"no journal", func() error {
			return RestoreGraphStore(ctx, frozen, target, cfg.InstanceID, node, frozenDigest)
		}},
		{"automatic startup", func() error {
			cfg := cfg
			cfg.RestoreOnStart = true
			return RestoreGraphStoreOnStartupWithBudgets(ctx, target, node, cfg, tarpstorage.Budgets{}, volume)
		}},
		{"different cut with same Origin", func() error {
			return RestoreGraphStoreWithAuthorCustody(ctx, older, target, cfg.InstanceID, node, olderDigest, tarpstorage.Budgets{}, journalFile, volume)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.run(); err == nil {
				t.Fatal("published an enrolled Graph without the exact frozen witness")
			}
			if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("failed restore selected a target: %v", err)
			}
		})
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if current, err := os.ReadFile(journalFile); err != nil || !bytes.Equal(current, frozenJournal) {
		t.Fatalf("restore changed the independent frozen journal: %v", err)
	}
	if observed := volume.Observe(); observed.AccountedBytes != 0 || observed.Refusals != 1 {
		t.Fatalf("enrolled restore did not settle its workspace accounting: %+v", observed)
	}
	restored, err := graphstore.OpenExisting(ctx, target, node)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	binding, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, restored)
	if err != nil || binding != identity.Digest() {
		t.Fatalf("restored enrollment %x, %v", binding, err)
	}
	if got, err := dataruntime.VerifyStoppedAuthorCut(ctx, restored, keyspace.Version, verified, nil, true); err != nil || got != frozenCut {
		t.Fatalf("restored image differs from the exact frozen Graph and Original: %+v %v", got, err)
	}
}
