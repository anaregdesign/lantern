package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/tarp"
	"github.com/prometheus/client_golang/prometheus"
)

const privateGraphBackupFormat = "lantern-graph-store-4"
const cutFile = "cut.json"
const nativeImage = "image"
const maxGraphCutBytes = 8192

// ErrPublicationUncertain means a point or restored target was renamed
// into place but syncing the parent directory failed. Inspect the point ID
// or restore target before retrying.
var ErrPublicationUncertain = errors.New("backup: graph storage publication durability is uncertain")

// ErrStagingCleanup marks a failed, unpublished attempt whose staging directory
// could not be removed. The error also wraps the original and filesystem errors.
var ErrStagingCleanup = errors.New("backup: cannot remove unpublished staging directory")

var errGraphPointMembers = errors.New("backup: unexpected private backup members")

type graphStoreCut struct {
	Format          string
	Instance        string
	ID              uint64
	Namespace       string
	DatabaseID      [16]byte
	StorageSequence uint64
	Revision        uint64
	Application     dataruntime.TarpBackupWitness
	Rows            [32]byte
}

// Seal the application witness as well as the native image so that
// retention cannot count a corrupted cut toward its minimum kept points.
func marshalGraphCut(cut graphStoreCut) ([]byte, error) {
	raw, err := json.Marshal(cut)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		graphStoreCut
		CutChecksum [sha256.Size]byte
	}{cut, sha256.Sum256(raw)})
}

// NewGraphStore takes the native backup source and its exact executor from one
// serving runtime. Public BackupSnapshot remains a logical graph export.
func NewGraphStore(runtime *dataruntime.ServingRuntime, cfg Config, reg prometheus.Registerer, logger *slog.Logger) *Backupper {
	db := runtime.GraphStore()
	var svc *dataruntime.Executor
	if db != nil {
		svc = runtime.Executor()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Backupper{svc: svc, graphStore: db, cfg: cfg, metrics: newMetrics(reg), logger: logger, now: time.Now,
		attempt: make(chan struct{}, 1), waiter: make(chan struct{}, 1), fs: newReceiptBackupFS(),
		production: ProductionSnapshot{Config: ProductionConfig{Enabled: cfg.Enabled, Interval: cfg.Interval, Retain: cfg.Retain}},
	}
}

func graphPointPrefix(instance string) string {
	return fmt.Sprintf("lantern-tarp-%x-", sha256.Sum256([]byte(instance)))
}

func graphPointID(id uint64) string { return fmt.Sprintf("%020d", id) }
func parseGraphPointID(value string) (uint64, bool) {
	if len(value) != 20 {
		return 0, false
	}
	id, err := strconv.ParseUint(value, 10, 64)
	return id, err == nil && id != 0 && graphPointID(id) == value
}

type graphPoint struct {
	id   uint64
	name string
}

func (b *Backupper) scanGraphPoints(ctx context.Context, visit func(graphPoint) error) error {
	prefix := graphPointPrefix(b.cfg.InstanceID)
	return b.scanReceiptBackupDirectory(func(entry os.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if suffix, ok := strings.CutPrefix(name, prefix); ok {
			if id, ok := parseGraphPointID(suffix); ok {
				return visit(graphPoint{id, name})
			}
		}
		return nil
	})
}

// latestGraphPoint selects by canonical name alone. Restore must verify that
// exact point, even if an older catalog entry would be easier to recover.
func (b *Backupper) latestGraphPoint(ctx context.Context) (graphPoint, error) {
	var latest graphPoint
	err := b.scanGraphPoints(ctx, func(point graphPoint) error {
		if point.id > latest.id {
			latest = point
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return graphPoint{}, nil
	}
	if err != nil {
		return graphPoint{}, err
	}
	return latest, nil
}

// withGraphPointsForPrune captures one directory listing. If its size cannot
// require pruning, use receives only the maximum canonical ID after releasing
// scratch. Otherwise it borrows the sealed keys in descending ID order.
func (b *Backupper) withGraphPointsForPrune(ctx context.Context, pruneAt int, afterScan func() error,
	use func(graphPoint, iter.Seq2[string, error]) error,
) error {
	if pruneAt > receiptBackupDirectoryMaxEntries {
		latest, err := b.latestGraphPoint(ctx)
		if err != nil {
			return err
		}
		if afterScan != nil && latest.id != 0 {
			if err := afterScan(); err != nil {
				return err
			}
		}
		return use(latest, nil)
	}
	var latest graphPoint
	var needsPrune bool
	err := b.graphStore.WithOrderedScratchKeys(ctx, 8, receiptBackupDirectoryMaxEntries,
		func(add func([]byte) error) (bool, error) {
			maxPoint, count, err := b.collectGraphPointKeys(ctx, add)
			if err != nil {
				return false, err
			}
			latest = maxPoint
			if afterScan != nil && count != 0 {
				if err := afterScan(); err != nil {
					return false, err
				}
			}
			needsPrune = count >= pruneAt
			return needsPrune, nil
		}, func(keys iter.Seq2[string, error]) error {
			return use(latest, keys)
		})
	if err != nil || needsPrune {
		return err
	}
	return use(latest, nil)
}

func (b *Backupper) collectGraphPointKeys(ctx context.Context, add func([]byte) error) (graphPoint, int, error) {
	var latest graphPoint
	var key [8]byte
	var count int
	var addErr error
	err := b.scanGraphPoints(ctx, func(point graphPoint) error {
		count++
		if point.id > latest.id {
			latest = point
		}
		binary.BigEndian.PutUint64(key[:], ^point.id)
		addErr = add(key[:])
		return addErr
	})
	if addErr == nil && errors.Is(err, fs.ErrNotExist) {
		return graphPoint{}, 0, nil
	}
	return latest, count, err
}

func (b *Backupper) backupGraphStore(ctx context.Context, source string, policy ProductionSnapshot) (stats Stats, err error) {
	defer func() {
		if err != nil {
			b.failed()
		}
	}()
	start := b.now()
	if err = b.reclaimGraphStage(); err != nil {
		return stats, err
	}
	if err = b.ensureReceiptBackupDirectory(); err != nil {
		return stats, err
	}
	retain := policy.Config.Retain
	if retain <= 0 {
		latest, err := b.latestGraphPoint(ctx)
		if err != nil {
			return stats, err
		}
		return b.publishGraphPoint(ctx, source, start, latest)
	}
	var published bool
	err = b.withGraphPointsForPrune(ctx, retain, nil, func(latest graphPoint, keys iter.Seq2[string, error]) error {
		point, err := b.publishGraphPoint(ctx, source, start, latest)
		stats = point
		if err != nil {
			return err
		}
		published = true
		if keys == nil {
			return nil
		}
		return b.pruneGraphPoints(ctx, keys, retain-1)
	})
	if err != nil && published {
		stats.RetentionError = err
		tick := graphPointPrefix(b.cfg.InstanceID) + graphPointID(stats.PointID)
		b.logger.Warn("backup: retention failed after publication", "point", tick, "err", err)
		return stats, nil
	}
	return stats, err
}

func (b *Backupper) publishGraphPoint(ctx context.Context, source string, start time.Time, latest graphPoint) (stats Stats, err error) {
	id := uint64(max(start.UnixNano(), 1))
	if latest.id >= id {
		if latest.id == math.MaxUint64 {
			return stats, errors.New("backup: graph storage recovery point ID exhausted")
		}
		id = latest.id + 1
	}
	if b.cfg.InstanceID == "" {
		return stats, errors.New("backup: graph storage recovery point requires instance ID")
	}
	tick := graphPointPrefix(b.cfg.InstanceID) + graphPointID(id)
	if source == "periodic" {
		b.logger.Info("backup: private graph storage backup started", "source", source, "tick_id", tick, "started_unix_ns", start.UnixNano())
	}
	cut := graphStoreCut{Format: privateGraphBackupFormat, ID: id, Instance: b.cfg.InstanceID, Namespace: b.cfg.NamespaceFormat}
	// Own the complete staging directory. No invalid point or half-written
	// witness can be discovered by another node or a restarting operator.
	path, err := os.MkdirTemp(b.cfg.Dir, ".graph-backup-")
	if err != nil {
		return stats, err
	}
	stage := &graphBackupStage{path: path}
	b.stage = stage
	var renamed bool
	defer func() {
		if renamed {
			b.releaseGraphStage()
		} else if cleanup := b.reclaimGraphStage(); cleanup != nil {
			err = errors.Join(err, cleanup)
		}
	}()
	if err = stage.pin(); err != nil {
		return stats, err
	}
	image := filepath.Join(path, nativeImage)
	admit := func(imageBytes uint64) error {
		return stage.reserveImage(ctx, b.graphStore.VolumeBudget(), imageBytes)
	}
	bind := func(gen, rev uint64, s *tarp.Snapshot) error {
		app, err := dataruntime.ReadTarpBackupWitness(ctx, b.graphStore.NodeID(), gen, s, cut.Namespace)
		if err != nil {
			return err
		}
		checksum, err := graphstore.StateDigest(ctx, gen, s)
		if err != nil {
			return err
		}
		cut.Revision, cut.Application, cut.Rows = rev, app, checksum
		return nil
	}
	info, err := b.graphStore.Backup(ctx, image, admit, bind)
	if err != nil {
		return stats, err
	}
	cut.DatabaseID, cut.StorageSequence = info.DatabaseID, info.LastUserSequence
	raw, err := marshalGraphCut(cut)
	if err != nil {
		return stats, err
	}
	if len(raw) > maxGraphCutBytes {
		return stats, errors.New("backup: oversized private cut")
	}
	if err := stage.checkName(); err != nil {
		return stats, err
	}
	f, err := privatefile.Create(filepath.Join(path, cutFile), os.O_WRONLY)
	if err != nil {
		return stats, err
	}
	if stage.lease != nil {
		if err := stage.lease.CheckFile(f); err != nil {
			return stats, errors.Join(err, f.Close())
		}
	}
	_, writeErr := f.Write(raw)
	if err = errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return stats, err
	}
	if err = b.fs.syncPointDir(path); err != nil {
		return stats, err
	}
	size, err := graphPointBytes(ctx, path)
	if err != nil {
		return stats, err
	}
	final := filepath.Join(b.cfg.Dir, tick)
	if err = ctx.Err(); err != nil {
		return stats, err
	}
	if err = stage.checkName(); err != nil {
		return stats, err
	}
	if renamed, err = renameReceiptBackupExclusive(path, final); err != nil {
		return stats, err
	}
	stats.PointID = id
	if err = b.fs.syncPointDir(b.cfg.Dir); err != nil {
		return stats, fmt.Errorf("%w for %s: %w", ErrPublicationUncertain, tick, err)
	}
	stats.Bytes, stats.Members = size, 2
	if b.metrics != nil {
		b.metrics.observeBackup(stats, b.now().Sub(start), b.now())
	}
	b.logger.Info("backup: wrote private graph storage recovery point", "source", source, "point", tick, "tick_id", tick, "started_unix_ns", start.UnixNano(), "finished_unix_ns", b.now().UnixNano(), "bytes", size, "cut_sha256", fmt.Sprintf("%x", sha256.Sum256(raw)), "local_seq", cut.Application.LocalSeq, "took", b.now().Sub(start))
	return stats, nil
}

func (f receiptBackupFS) cleanupGraphStage(stage string, cause error) error {
	if err := f.removeStage(stage); err != nil {
		return errors.Join(cause, fmt.Errorf("%w %q: %w", ErrStagingCleanup, stage, err))
	}
	return cause
}

// RetryRetention applies the current retention policy to existing recovery
// points without capturing a new image. Publication and cleanup share the same
// attempt guard and may return ErrProductionBusy.
func (b *Backupper) RetryRetention(ctx context.Context) error {
	if b == nil || b.graphStore == nil {
		return ErrProductionUnavailable
	}
	if err := b.acquireAttempt(ctx, false); err != nil {
		return err
	}
	defer b.releaseAttempt()
	retain := b.Production().Config.Retain
	if retain == 0 {
		return ctx.Err()
	}
	return b.withGraphPointsForPrune(ctx, retain, func() error {
		// Also make durable any earlier deletion whose directory sync failed.
		return b.fs.syncPointDir(b.cfg.Dir)
	}, func(latest graphPoint, keys iter.Seq2[string, error]) error {
		if latest.id == 0 {
			return nil
		}
		if keys == nil {
			return ctx.Err()
		}
		return b.pruneGraphPoints(ctx, keys, retain)
	})
}

// Only independently verified, complete points owned by this node can count
// toward retention or be removed. Points are ordered newest first.
func (b *Backupper) pruneGraphPoints(ctx context.Context, keys iter.Seq2[string, error], keep int) error {
	prefix := graphPointPrefix(b.cfg.InstanceID)
	for key, err := range keys {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		id := ^binary.BigEndian.Uint64([]byte(key))
		dir := filepath.Join(b.cfg.Dir, prefix+graphPointID(id))
		old, _, _, err := loadGraphPoint(ctx, dir, b.cfg.InstanceID, id, b.cfg.NamespaceFormat)
		if err != nil || old.Application.NodeID != b.graphStore.NodeID() {
			continue
		}
		if keep > 0 {
			keep--
			continue
		}
		if err := b.fs.removePoint(dir); err != nil {
			return err
		}
		if err := b.fs.syncPointDir(b.cfg.Dir); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// validateGraphPointMembers checks the fixed outer shape without materializing
// the directory. Directory order does not determine which members are valid.
func validateGraphPointMembers(dir string) error {
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !dirInfo.IsDir() {
		return errors.New("backup: private backup is not a directory")
	}
	root, err := os.Open(dir)
	if err != nil {
		return err
	}
	var cut bool
	var image bool
	if err := scanBackupDirectory(root, 3, func(entry os.DirEntry) error {
		switch {
		case entry.Name() == cutFile && entry.Type().IsRegular() && !cut:
			cut = true
		case entry.Name() == nativeImage && entry.IsDir() && !image:
			image = true
		default:
			return errGraphPointMembers
		}
		return nil
	}); err != nil {
		return err
	}
	if !cut || !image {
		return errGraphPointMembers
	}
	return nil
}

// graphPointBytes counts the producer-owned stage without a preview allowance.
func graphPointBytes(ctx context.Context, root string) (int64, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return 0, err
	}
	var size int64
	var count func(string, fs.DirEntry) error
	count = func(path string, entry fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			dir, err := os.Open(path)
			if err != nil {
				return err
			}
			return scanBackupDirectory(dir, receiptBackupDirectoryReadBatch, func(child os.DirEntry) error {
				return count(filepath.Join(path, child.Name()), child)
			})
		}
		n, err := graphPointMemberBytes(entry)
		if err != nil {
			return err
		}
		if n > math.MaxInt64-size {
			return errors.New("backup: invalid private backup size")
		}
		size += n
		return nil
	}
	err = count(root, fs.FileInfoToDirEntry(info))
	return size, err
}

func graphPointMemberBytes(entry fs.DirEntry) (int64, error) {
	if !entry.Type().IsRegular() {
		return 0, errors.New("backup: unexpected non-regular private backup member")
	}
	info, err := entry.Info()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if size < 0 {
		return 0, errors.New("backup: invalid private backup size")
	}
	return size, nil
}

func loadGraphPoint(ctx context.Context, dir, instance string, id uint64, namespace string) (graphStoreCut, []byte, tarp.BackupInfo, error) {
	var cut graphStoreCut
	var empty tarp.BackupInfo
	if err := validateGraphPointMembers(dir); err != nil {
		return cut, nil, empty, err
	}
	f, err := os.Open(filepath.Join(dir, cutFile))
	if err != nil {
		return cut, nil, empty, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxGraphCutBytes+1))
	err = errors.Join(readErr, f.Close())
	if len(raw) > maxGraphCutBytes {
		return cut, nil, empty, errors.New("backup: oversized private cut")
	}
	if err != nil {
		return cut, nil, empty, err
	}
	if err = json.Unmarshal(raw, &cut); err != nil {
		return cut, nil, empty, err
	}
	match, err := marshalGraphCut(cut)
	if err != nil || !bytes.Equal(raw, match) || cut.Format != privateGraphBackupFormat || cut.Instance != instance || cut.ID != id || id == 0 || cut.Namespace != namespace || cut.Application.Generation == 0 || cut.Application.NodeID == (hlc.NodeID{}) || cut.Rows == ([32]byte{}) {
		return cut, nil, empty, errors.New("backup: invalid private backup cut")
	}
	info, err := tarp.VerifyBackup(ctx, filepath.Join(dir, nativeImage))
	if err != nil {
		return cut, nil, empty, err
	}
	if info.DatabaseID != cut.DatabaseID || info.LastUserSequence != cut.StorageSequence {
		return cut, nil, empty, errors.New("backup: native backup belongs to a different cut")
	}
	return cut, raw, info, nil
}
