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

// VolumeBudget accounts for simultaneous reservations on each filesystem.
// Every cooperating caller must share the same owner. Fresh admission compares
// rounded logical scratch bytes and per-file allowances with the configured
// cap. Mandatory accepted work can charge the same owner beyond that cap.
// A nil configuration disables shared admission.
type VolumeBudget struct {
	maxBytes uint64
	mu       sync.Mutex
	live     map[volumeIdentity]uint64
	recovery map[directoryIdentity][]directoryRecovery
	refusals uint64
}

// NewVolumeBudget assigns the same fresh admission cap independently to each
// filesystem. A zero cap allows no fresh reservation.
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
	return b.reserveFile(ctx, file, payloadBytes, files, false)
}

// ReserveAccepted accounts for mandatory verification or repair of already
// selected state. It charges the opened filesystem for the lease lifetime and
// reduces capacity for fresh work even if the fresh cap is already exhausted.
// The caller proves the accepted work's own finite bound before reserving it.
func (b *VolumeBudget) ReserveAccepted(ctx context.Context, file *os.File, payloadBytes, files uint64) (*VolumeLease, error) {
	return b.reserveFile(ctx, file, payloadBytes, files, true)
}

func (b *VolumeBudget) reserveFile(ctx context.Context, file *os.File, payloadBytes, files uint64, accepted bool) (*VolumeLease, error) {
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
	return b.reserveConnection(ctx, raw, payloadBytes, files, accepted)
}

// ReserveConnection borrows the connection only for filesystem inspection.
// A zero file count accounts only for the rounded aggregate payload bytes.
func (b *VolumeBudget) ReserveConnection(ctx context.Context, raw syscall.RawConn, payloadBytes, files uint64) (*VolumeLease, error) {
	return b.reserveConnection(ctx, raw, payloadBytes, files, false)
}

func (b *VolumeBudget) reserveConnection(ctx context.Context, raw syscall.RawConn, payloadBytes, files uint64, accepted bool) (*VolumeLease, error) {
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
	limit := b.maxBytes
	if accepted {
		limit = math.MaxUint64
	}
	used := b.live[volume]
	availableBlocks := (limit - min(used, limit)) / blockSize
	if blocks > availableBlocks || files > (availableBlocks-blocks)/2 {
		if accepted {
			return nil, errors.New("scratch: accepted volume charge exceeds representable bytes")
		}
		b.refusals += min(uint64(1), math.MaxUint64-b.refusals)
		return nil, ErrVolumeBudget
	}
	bytes := (blocks + 2*files) * blockSize
	b.live[volume] = used + bytes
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
