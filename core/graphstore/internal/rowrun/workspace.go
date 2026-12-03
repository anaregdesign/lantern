package rowrun

import "sync"

// Workspace tracks the open sort-run descriptors and encoded bytes owned
// by the sorters sharing it. Bytes are logical file lengths.
type Workspace struct {
	mu       sync.Mutex
	snapshot WorkspaceObservation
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

func (w *Workspace) open() {
	w.mu.Lock()
	defer w.mu.Unlock()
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
