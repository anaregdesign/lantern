package backup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	productionPreviewMaxBytes      = 64 << 20
	productionPreviewMaxCandidates = 1024

	// A private point has cut.json, image/, BACKUP, CURRENT, one MANIFEST,
	// and DATA members. Even the pinned Tarp format's empty active DATA
	// segment has a 64-byte header; sealed segments are larger.
	previewFixedPointMembers  = 5
	previewMinNativeDATABytes = 64
)

// ErrRetentionPreviewLimit means the connected node cannot provide a complete
// retention preview within its fixed read/validation bounds.
var ErrRetentionPreviewLimit = errors.New("backup: retention preview limit exceeded")

// RetentionPreview describes only this connected producer's valid recovery
// points. It contains no paths or contents and is not a cluster-wide inventory.
// Counts may be partial unless Complete is true. Fingerprint binds the observed
// valid catalog; it does not freeze external filesystem writers.
type RetentionPreview struct {
	Generation            uint64
	Retain                int
	ValidBackups          int
	ValidBytes            int64
	PruneBackups          int
	PruneBytes            int64
	AcknowledgementNeeded bool
	Complete              bool
	Fingerprint           string
}

type retentionPreviewCandidate struct {
	name   string
	stamp  uint64
	size   int64
	digest [sha256.Size]byte
}

type retentionPreviewBudget struct {
	bytesLeft   int64
	membersLeft int64
}

// PreviewRetention validates owned candidates without modifying the directory.
// Reduction review must reject an incomplete preview. Keep-all adoption need
// not request a preview and therefore remains possible for a large catalog.
// A full attempt queue is returned as ErrProductionBusy.
func (b *Backupper) PreviewRetention(ctx context.Context, retain int) (RetentionPreview, error) {
	return b.previewRetention(ctx, retain, productionPreviewMaxBytes, productionPreviewMaxCandidates)
}

func (b *Backupper) previewRetention(ctx context.Context, retain int, maxBytes int64, maxCandidates int) (preview RetentionPreview, err error) {
	if err := b.acquireAttempt(ctx, false); err != nil {
		return preview, err
	}
	defer b.releaseAttempt()
	preview, _, err = b.retentionCatalog(ctx, retain, maxBytes, maxCandidates)
	return preview, err
}

// retentionCatalog requires the existing attempt guard.
func (b *Backupper) retentionCatalog(ctx context.Context, retain int, maxBytes int64, maxCandidates int) (preview RetentionPreview, candidates []retentionPreviewCandidate, err error) {
	if err := ctx.Err(); err != nil {
		return preview, nil, err
	}
	current := b.Production()
	next := current.Config
	next.Retain = retain
	preview = RetentionPreview{
		Generation: current.Generation, Retain: retain,
		AcknowledgementNeeded: RetentionAcknowledgementRequired(current, next),
	}
	if retain < 0 {
		return preview, nil, errors.New("backup: retention preview retain is outside supported bounds")
	}
	if strings.TrimSpace(b.cfg.Dir) == "" {
		preview.Complete = true
		preview.Fingerprint = fmt.Sprintf("%x", sha256.Sum256(nil))
		return preview, nil, nil
	}
	if b.graphStore == nil {
		return preview, nil, ErrProductionUnavailable
	}
	budget := retentionPreviewBudget{
		bytesLeft: maxBytes,
		// Bound work even for empty or malformed files without excluding a
		// supported image that fits the existing byte and candidate caps.
		membersLeft: maxBytes/previewMinNativeDATABytes +
			previewFixedPointMembers*int64(min(maxCandidates, receiptBackupDirectoryMaxEntries)),
	}
	validated := 0
	visited := false
	err = b.scanReceiptBackupDirectory(func(entry os.DirEntry) error {
		visited = true
		if err := ctx.Err(); err != nil {
			return err
		}
		prefix := graphPointPrefix(b.cfg.InstanceID)
		suffix, own := strings.CutPrefix(entry.Name(), prefix)
		id, valid := parseGraphPointID(suffix)
		if !own || !valid || !entry.IsDir() {
			return nil
		}
		validated++
		if validated > maxCandidates {
			return ErrRetentionPreviewLimit
		}
		path := filepath.Join(b.cfg.Dir, entry.Name())
		size, err := b.censusRetentionPoint(ctx, path, &budget)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		cut, raw, _, err := loadGraphPoint(ctx, path, b.cfg.InstanceID, id, b.cfg.NamespaceFormat)
		if err != nil {
			return previewCandidateError(err)
		}
		if cut.Application.NodeID != b.graphStore.NodeID() {
			return nil
		}
		candidates = append(candidates, retentionPreviewCandidate{name: entry.Name(), stamp: id, size: size, digest: sha256.Sum256(raw)})
		return nil
	})
	if errors.Is(err, os.ErrNotExist) && !visited {
		err = nil
	}
	if errors.Is(err, errReceiptBackupDirectoryLimit) {
		err = ErrRetentionPreviewLimit
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].stamp > candidates[j].stamp })
	hash := sha256.New()
	for i, candidate := range candidates {
		preview.ValidBackups++
		preview.ValidBytes += candidate.size
		if retain > 0 && i >= retain {
			preview.PruneBackups++
			preview.PruneBytes += candidate.size
		}
		_, _ = fmt.Fprintf(hash, "%d:%s:%d:%x\n", candidate.stamp, candidate.name, candidate.size, candidate.digest)
	}
	preview.Complete = err == nil
	if preview.Complete {
		preview.Fingerprint = fmt.Sprintf("%x", hash.Sum(nil))
	}
	return preview, candidates, err
}

func (b *Backupper) censusRetentionPoint(ctx context.Context, path string, budget *retentionPreviewBudget) (int64, error) {
	var size int64
	count := func(entry os.DirEntry) error {
		if entry.IsDir() {
			// Refuse an incomplete census rather than count an uninspected
			// subtree as zero bytes. A native Tarp image is flat.
			return ErrRetentionPreviewLimit
		}
		n, err := graphPointMemberBytes(entry)
		if err != nil {
			return err
		}
		if n > budget.bytesLeft {
			return ErrRetentionPreviewLimit
		}
		budget.bytesLeft -= n
		size += n
		return nil
	}
	scan := func(dirPath string, visit func(os.DirEntry) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir, err := b.fs.openDir(dirPath)
		if err != nil {
			return err
		}
		return scanBackupDirectory(dir, receiptBackupDirectoryReadBatch, func(entry os.DirEntry) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if budget.membersLeft <= 0 {
				return ErrRetentionPreviewLimit
			}
			budget.membersLeft--
			return visit(entry)
		})
	}
	root, err := b.fs.lstat(path)
	if err != nil {
		return 0, err
	}
	if !root.IsDir() {
		err = count(fs.FileInfoToDirEntry(root))
		return size, err
	}
	err = scan(path, func(entry os.DirEntry) error {
		if entry.Name() == nativeImage && entry.IsDir() {
			return scan(filepath.Join(path, nativeImage), count)
		}
		return count(entry)
	})
	return size, err
}

func previewCandidateError(err error) error {
	var pathError *os.PathError
	if errors.Is(err, ErrRetentionPreviewLimit) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || errors.As(err, &pathError) || errors.Is(err, io.ErrNoProgress) {
		return err
	}
	// Malformed/unsupported contents are neither counted nor prune candidates.
	return nil
}
