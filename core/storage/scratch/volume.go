package scratch

import (
	"context"
	"errors"
	"math"
	"os"
	"sync"
	"syscall"
)

// ErrVolumeBudget reports that a reservation does not fit the configured
// capacity of the cooperating scratch writers on its filesystem.
var ErrVolumeBudget = errors.New("scratch: volume reservation exceeds its accounted byte budget")

// VolumeBudget bounds the simultaneous reservations charged to one filesystem.
// Every cooperating caller must share the same owner. The cap covers rounded
// logical scratch bytes and per-file allowances, not free space or files
// written outside this owner. A nil configuration disables shared admission.
type VolumeBudget struct {
	maxBytes uint64
	mu       sync.Mutex
	live     map[volumeIdentity]uint64
	recovery map[directoryIdentity][]directoryRecovery
	refusals uint64
}

// NewVolumeBudget assigns the same accounted byte cap independently to each
// filesystem. A zero cap allows no scratch reservation.
func NewVolumeBudget(maxBytes uint64) *VolumeBudget {
	return &VolumeBudget{maxBytes: maxBytes, live: make(map[volumeIdentity]uint64)}
}

// VolumeObservation contains this owner's live charges and lifetime capacity
// refusals across its filesystems.
type VolumeObservation struct {
	AccountedBytes uint64
	Refusals       uint64
}

// Observe takes one sample without accessing the filesystems.
func (b *VolumeBudget) Observe() VolumeObservation {
	if b == nil {
		return VolumeObservation{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	sample := VolumeObservation{Refusals: b.refusals}
	for _, bytes := range b.live {
		sample.AccountedBytes += min(bytes, math.MaxUint64-sample.AccountedBytes)
	}
	return sample
}

// VolumeLease owns a complete finite reservation. Keep it by pointer and
// release it after all its files have closed and any names have been removed.
type VolumeLease struct {
	owner   *VolumeBudget
	volume  volumeIdentity
	bytes   uint64
	release sync.Once
}

// Reserve identifies the actual filesystem from the already-open scratch
// file or directory. The charge covers the maximum simultaneous payload and
// one block each for per-file rounding and metadata.
func (b *VolumeBudget) Reserve(ctx context.Context, file *os.File, payloadBytes, files uint64) (*VolumeLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if file == nil || files == 0 {
		return nil, errors.New("scratch: volume reservation requires an open file or directory and a positive file limit")
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
	return b.ReserveConnection(ctx, raw, payloadBytes, files)
}

// ReserveConnection borrows the connection only for filesystem inspection.
// A zero file count accounts for the rounded aggregate encoded bytes when
// the provider supplies no per-file dimensions, as with a Tarp backup image.
func (b *VolumeBudget) ReserveConnection(ctx context.Context, raw syscall.RawConn, payloadBytes, files uint64) (*VolumeLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if raw == nil || payloadBytes == 0 && files == 0 {
		return nil, errors.New("scratch: volume reservation requires a scratch connection and a positive charge")
	}
	volume, blockSize, err := identifyVolumeConnection(raw)
	if err != nil {
		return nil, err
	}
	blocks := payloadBytes / blockSize
	if payloadBytes%blockSize != 0 {
		blocks++
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	availableBlocks := (b.maxBytes - b.live[volume]) / blockSize
	if blocks > availableBlocks || files > (availableBlocks-blocks)/2 {
		b.refusals += min(uint64(1), math.MaxUint64-b.refusals)
		return nil, ErrVolumeBudget
	}
	bytes := (blocks + 2*files) * blockSize
	b.live[volume] += bytes
	return &VolumeLease{owner: b, volume: volume, bytes: bytes}, nil
}

// CheckFile ensures that another file charged to this lease belongs to the
// same filesystem. The caller must check before growing that file.
func (l *VolumeLease) CheckFile(file *os.File) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	return l.CheckConnection(raw)
}

// CheckConnection checks a borrowed handle without taking ownership of it.
func (l *VolumeLease) CheckConnection(raw syscall.RawConn) error {
	if raw == nil {
		return errors.New("scratch: volume verification requires an open handle")
	}
	volume, _, err := identifyVolumeConnection(raw)
	if err == nil && volume != l.volume {
		err = errors.New("scratch: file belongs to a different filesystem from its lease")
	}
	return err
}

// Release returns the allotted capacity once. A nil lease needs no release.
func (l *VolumeLease) Release() {
	if l == nil {
		return
	}
	l.release.Do(func() {
		b := l.owner
		b.mu.Lock()
		defer b.mu.Unlock()
		b.live[l.volume] -= l.bytes
		if b.live[l.volume] == 0 {
			delete(b.live, l.volume)
		}
	})
}
