package rowrun

import (
	"context"
	"errors"
	"os"
	"sync"

	"github.com/anaregdesign/lantern/core/storage/scratch"
)

var errWorkspaceOpenFiles = errors.New("rowrun: open file budget exhausted")

// ErrByteLease means a plan may use only the resident coalescer.
var ErrByteLease = errors.New("rowrun: logical scratch byte budget exhausted")

// ErrByteLeaseExceeded means the producer underestimated its complete plan.
var ErrByteLeaseExceeded = errors.New("rowrun: write exceeds reserved scratch bytes")

// ByteLease bounds live encoded bytes across one serial sort plan.
// By default volume admission reserves the plan's full limit on first spill.
// A zero limit forbids a spill.
type ByteLease struct {
	Limit        uint64
	Volume       *scratch.VolumeBudget
	used         uint64
	volume       *scratch.VolumeLease
	perRunVolume bool
	accepted     bool
}

// NewPerRunByteLease reserves volume for each run until it closes. A merge
// reserves the sum of its input sizes, exact for distinct physical keys.
func NewPerRunByteLease(limit uint64, volume *scratch.VolumeBudget, accepted bool) *ByteLease {
	return &ByteLease{Limit: limit, Volume: volume, perRunVolume: true, accepted: accepted}
}

func (l *ByteLease) admitFile(ctx context.Context, file *os.File, workspace *Workspace, encoded uint64) (*scratch.VolumeLease, error) {
	if l == nil || l.Volume == nil {
		return nil, nil
	}
	if workspace == nil || workspace.maxOpenFiles == 0 {
		return nil, ErrByteLease
	}
	if l.volume != nil {
		if err := l.volume.CheckFile(file); err != nil {
			return nil, errors.Join(ErrByteLease, err)
		}
		return nil, nil
	}
	bytes, files := l.Limit, workspace.maxOpenFiles
	if l.perRunVolume {
		bytes, files = encoded, 1
	}
	reserve := l.Volume.Reserve
	if l.accepted {
		reserve = l.Volume.ReserveAccepted
	}
	lease, err := reserve(ctx, file, bytes, files)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.Join(ErrByteLease, err)
	}
	if l.perRunVolume {
		return lease, nil
	}
	l.volume = lease
	return nil, nil
}

// CloseVolume returns the shared reservation after every run has closed.
func (l *ByteLease) CloseVolume() {
	if l != nil && l.used == 0 {
		l.volume.Release()
		l.volume = nil
	}
}

func (l *ByteLease) reserve(n uint64) error {
	if n > l.Limit-l.used {
		return ErrByteLeaseExceeded
	}
	l.used += n
	return nil
}

func (l *ByteLease) release(n uint64) {
	l.used -= n
}

// Workspace tracks the open sort-run descriptors and encoded bytes owned
// by the sorters sharing it. Bytes are logical file lengths.
type Workspace struct {
	maxLevels    int
	maxOpenFiles uint64
	mu           sync.Mutex
	opening      uint64
	snapshot     WorkspaceObservation
}

// NewWorkspace shares the supplied descriptor bound across ordinary sorters.
// Each sorter folds additional carries into its highest level. The caller
// budgets the overlapping sealed runs and transient output descriptors. Zero
// leaves the corresponding limit unset.
func NewWorkspace(maxLevels int, maxOpenFiles uint64) Workspace {
	return Workspace{maxLevels: maxLevels, maxOpenFiles: maxOpenFiles}
}

// WorkspaceObservation reports current ownership and high waters.
type WorkspaceObservation struct {
	OpenFiles        uint64
	EncodedBytes     uint64
	PeakOpenFiles    uint64
	PeakEncodedBytes uint64
}

// Observe samples the current and lifetime high-water values together.
func (w *Workspace) Observe() WorkspaceObservation {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.snapshot
}

func (w *Workspace) reserveOpen() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.maxOpenFiles != 0 && w.snapshot.OpenFiles+w.opening >= w.maxOpenFiles {
		return errWorkspaceOpenFiles
	}
	w.opening++
	return nil
}

func (w *Workspace) finishOpen(opened bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.opening--
	if !opened {
		return
	}
	w.snapshot.OpenFiles++
	w.snapshot.PeakOpenFiles = max(w.snapshot.PeakOpenFiles, w.snapshot.OpenFiles)
}

func (w *Workspace) written(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.snapshot.EncodedBytes += uint64(n)
	w.snapshot.PeakEncodedBytes = max(w.snapshot.PeakEncodedBytes, w.snapshot.EncodedBytes)
}

func (w *Workspace) close(size int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.snapshot.OpenFiles--
	w.snapshot.EncodedBytes -= uint64(size)
}
