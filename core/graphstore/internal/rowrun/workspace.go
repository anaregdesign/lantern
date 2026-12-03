package rowrun

import (
	"errors"
	"sync"
)

var errWorkspaceOpenFiles = errors.New("rowrun: open file budget exhausted")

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
