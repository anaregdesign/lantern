package scratch

import (
	"context"
	"errors"
	"os"
	"syscall"
)

var errDirectoryRecovery = errors.New("scratch: outstanding directory lease requires authenticated recovery")

type directoryIdentity struct{ device, inode uint64 }

type directoryRecovery struct {
	file  *os.File // pins the actual directory identity until recovery
	owner [16]byte
	lease *VolumeLease
}

// ReserveRecoverableDirectory reserves candidate bytes on the actual directory
// borrowed from the writer and pins that directory independently of its handle.
// Call finish exactly once. A true argument releases the charge. A false
// argument keeps it in this owner until successful authenticated recovery.
func (b *VolumeBudget) ReserveRecoverableDirectory(ctx context.Context, borrowed syscall.RawConn, path string, owner [16]byte, payloadBytes, files uint64) (finish func(bool), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if borrowed == nil || owner == ([16]byte{}) {
		return nil, errors.New("scratch: directory reservation requires a borrowed directory and owner identity")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if finish == nil {
			err = errors.Join(err, file.Close())
		}
	}()
	identity, err := openDirectoryIdentity(file)
	if err != nil {
		return nil, err
	}
	actual, err := identifyDirectoryConnection(borrowed)
	if err != nil {
		return nil, err
	}
	if actual != identity {
		return nil, errors.New("scratch: staged file directory differs from its recovery directory")
	}
	lease, err := b.ReserveConnection(ctx, borrowed, payloadBytes, files)
	if err != nil {
		return nil, err
	}
	return func(resolved bool) {
		if resolved {
			_ = file.Close()
			lease.Release()
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.recovery == nil {
			b.recovery = make(map[directoryIdentity][]directoryRecovery)
		}
		b.recovery[identity] = append(b.recovery[identity], directoryRecovery{file: file, owner: owner, lease: lease})
	}, nil
}

// ResolveDirectory discharges only charges for the same open directory and
// authenticated storage owner. Set recovered after an exclusive reopen has
// validated the storage selection and durably cleaned unselected candidates.
func (b *VolumeBudget) ResolveDirectory(path string, owner [16]byte, recovered bool) error {
	b.mu.Lock()
	empty := len(b.recovery) == 0
	b.mu.Unlock()
	if empty {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	identity, err := openDirectoryIdentity(file)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	b.mu.Lock()
	pending := b.recovery[identity]
	for _, entry := range pending {
		if !recovered || entry.owner != owner {
			b.mu.Unlock()
			return errDirectoryRecovery
		}
	}
	delete(b.recovery, identity)
	b.mu.Unlock()
	for _, entry := range pending {
		_ = entry.file.Close()
		entry.lease.Release()
	}
	return nil
}

func openDirectoryIdentity(file *os.File) (directoryIdentity, error) {
	connection, err := file.SyscallConn()
	if err != nil {
		return directoryIdentity{}, err
	}
	return identifyDirectoryConnection(connection)
}
