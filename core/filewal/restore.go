package filewal

import (
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/anaregdesign/lantern/core/mutationlog"
)

// CreateLeasedLogWithFileWAL creates a new durable Log while holding one
// exclusive path lease from file creation through shutdown. An existing WAL is
// never overwritten or silently resumed. The returned owner closes the Log
// and writer before releasing the lease. This only establishes WAL/Log
// ownership; callers still own application-level publication and recovery.
func CreateLeasedLogWithFileWAL(path string, opts mutationlog.Options, encode func(mutationlog.MutationOp) ([]byte, error)) (*mutationlog.Log, io.Closer, error) {
	if opts.WAL != nil {
		return nil, nil, errors.New("mutationlog: leased Log cannot replace a configured WAL")
	}
	if encode == nil {
		return nil, nil, errors.New("mutationlog: FileWAL encoder is nil")
	}
	lease, err := AcquireFileWALLease(path)
	if err != nil {
		return nil, nil, err
	}
	transferred := false
	var wal *FileWAL
	defer func() {
		if !transferred {
			if wal != nil {
				_ = wal.Close()
			}
			_ = lease.Close()
		}
	}()
	err = lease.WithPath(func(canonicalPath string) error {
		var createErr error
		wal, createErr = CreateFileWAL(canonicalPath, encode)
		return createErr
	})
	if err != nil {
		return nil, nil, errors.Join(err, lease.Close())
	}
	opts.WAL = wal
	log := mutationlog.New(opts)
	transferred = true
	return log, &leasedFileWALLogCloser{
		owner: &resumedLogCloser{log: log, wal: wal},
		lease: lease,
	}, nil
}

// CreateLeasedLogWithFileWALTip creates a fresh WAL and tip sidecar under one
// lease, binds their empty genesis frontier, and retains all three owners
// through Log shutdown. Existing or partially created files fail closed;
// callers must not remove them automatically after an uncertain creation
// failure. binding must identify the active application epoch and policy.
func CreateLeasedLogWithFileWALTip(
	path string,
	opts mutationlog.Options,
	encode func(mutationlog.MutationOp) ([]byte, error),
	binding [32]byte,
) (_ *mutationlog.Log, _ io.Closer, err error) {
	if opts.WAL != nil || encode == nil || binding == ([32]byte{}) {
		return nil, nil, errors.New("mutationlog: fresh tipped Log requires a FileWAL encoder, binding, and no configured WAL")
	}
	lease, err := AcquireFileWALLease(path)
	if err != nil {
		return nil, nil, err
	}
	var wal *FileWAL
	var tip *FileWALTipJournal
	transferred := false
	defer func() {
		if !transferred {
			if tip != nil {
				err = errors.Join(err, tip.Close())
			}
			if wal != nil {
				err = errors.Join(err, wal.Close())
			}
			err = errors.Join(err, lease.Close())
		}
	}()
	err = lease.WithPath(func(canonicalPath string) error {
		var createErr error
		wal, createErr = CreateFileWAL(canonicalPath, encode)
		if createErr != nil {
			return createErr
		}
		tip, createErr = CreateFileWALTipJournal(canonicalPath, binding)
		if createErr != nil {
			return createErr
		}
		// A new O_EXCL FileWAL must contain only its version header. Reject
		// any unexpected frame rather than attesting unknown application data.
		unexpectedFrame := func([]byte) (mutationlog.MutationOp, error) {
			return nil, ErrFileWALTipMismatch
		}
		if createErr = tip.VerifyAndCatchUp(canonicalPath, unexpectedFrame, func(mutationlog.Entry) error {
			return ErrFileWALTipMismatch
		}); createErr != nil {
			return createErr
		}
		return wal.BindTipJournal(tip)
	})
	if err != nil {
		return nil, nil, err
	}
	opts.WAL = wal
	log := mutationlog.New(opts)
	transferred = true
	return log, &leasedFileWALTipLogCloser{
		owner: &resumedLogCloser{log: log, wal: wal},
		tip:   tip,
		lease: lease,
	}, nil
}

type leasedFileWALTipLogCloser struct {
	owner io.Closer
	tip   *FileWALTipJournal
	lease *FileWALLease
}

func (c *leasedFileWALTipLogCloser) Close() error {
	return errors.Join(c.owner.Close(), c.tip.Close(), c.lease.Close())
}

// ResumeLogFromFileWAL validates and replays a complete FileWAL, then returns
// an in-memory Log at exactly the same local sequence frontier. restore must
// install every decoded entry into application state before returning nil.
// File framing, checksums, contiguous sequences, and payload decoding are
// checked in full before restore is called for the first entry. Replay only
// fills the bounded Log ring: it never rewrites the WAL or fans out entries.
// The first later Log commit uses the sequence after the recovered frontier.
//
// opts.WAL must be nil because the returned Log is bound to the resumed
// FileWAL. The returned io.Closer stops the Log and then closes its WAL; callers
// must use it when finished rather than closing the WAL independently. The
// caller must own the WAL path exclusively throughout replay and operation.
// decode must produce the same result across the validation and restore passes,
// and restored Entry.Op payloads must remain immutable while retained.
// On any error, neither a Log nor a closer is returned, and restore's partial
// application state must be discarded by the caller.
//
// This helper certifies the Log sequence and replay window. The owner
// validates the resulting application state before admitting new work.
func ResumeLogFromFileWAL(
	path string,
	opts mutationlog.Options,
	encode func(mutationlog.MutationOp) ([]byte, error),
	decode func([]byte) (mutationlog.MutationOp, error),
	restore func(mutationlog.Entry) error,
) (*mutationlog.Log, io.Closer, error) {
	return resumeLogFromFileWAL(path, opts, encode, decode, nil, restore, nil, 0)
}

// ResumeLogFromFileWALSuffix validates the complete WAL but restores and
// retains only records strictly after boundarySeq. The returned Log preserves
// the WAL-local sequence frontier, treats every earlier sequence (including
// the private boundary record itself) as evicted, and gaps subscriptions that
// request it. The caller must already have validated and installed the
// detached application baseline certified by boundarySeq.
func ResumeLogFromFileWALSuffix(
	path string,
	opts mutationlog.Options,
	encode func(mutationlog.MutationOp) ([]byte, error),
	decode func([]byte) (mutationlog.MutationOp, error),
	restore func(mutationlog.Entry) error,
	boundarySeq uint64,
) (*mutationlog.Log, io.Closer, error) {
	if boundarySeq == 0 || boundarySeq == math.MaxUint64 {
		return nil, nil, fmt.Errorf("%w: invalid restore boundary %d", ErrFileWALSequence, boundarySeq)
	}
	return resumeLogFromFileWAL(path, opts, encode, decode, nil, restore, nil, boundarySeq)
}

// ResumeLogFromFileWALWithTip requires an existing tip journal from the same
// exclusive path lease. It replays the complete WAL into the caller's
// detached application state, checks its published prefix against the tip,
// durably attests any valid extra suffix, and binds that journal to every
// future FileWAL.Write before constructing the live Log. The caller owns
// closing the journal after the returned Log owner and before the lease.
// A failed restore may have changed application state; discard it.
func ResumeLogFromFileWALWithTip(
	path string,
	opts mutationlog.Options,
	encode func(mutationlog.MutationOp) ([]byte, error),
	decode func([]byte) (mutationlog.MutationOp, error),
	validate func(mutationlog.Entry) error,
	restore func(mutationlog.Entry) error,
	tip *FileWALTipJournal,
) (*mutationlog.Log, io.Closer, error) {
	if validate == nil || tip == nil {
		return nil, nil, errors.New("mutationlog: FileWAL tip validator and journal are required")
	}
	return resumeLogFromFileWAL(path, opts, encode, decode, validate, restore, tip, 0)
}

// ResumeLogFromFileWALWithTipSuffix is the tip-certified counterpart of
// [ResumeLogFromFileWALSuffix]. Validation and tip catch-up still cover the
// complete WAL; only application restore and retained-ring reconstruction
// start after boundarySeq.
func ResumeLogFromFileWALWithTipSuffix(
	path string,
	opts mutationlog.Options,
	encode func(mutationlog.MutationOp) ([]byte, error),
	decode func([]byte) (mutationlog.MutationOp, error),
	validate func(mutationlog.Entry) error,
	restore func(mutationlog.Entry) error,
	tip *FileWALTipJournal,
	boundarySeq uint64,
) (*mutationlog.Log, io.Closer, error) {
	if validate == nil || tip == nil {
		return nil, nil, errors.New("mutationlog: FileWAL tip validator and journal are required")
	}
	if boundarySeq == 0 || boundarySeq == math.MaxUint64 {
		return nil, nil, fmt.Errorf("%w: invalid restore boundary %d", ErrFileWALSequence, boundarySeq)
	}
	return resumeLogFromFileWAL(path, opts, encode, decode, validate, restore, tip, boundarySeq)
}

func resumeLogFromFileWAL(
	path string,
	opts mutationlog.Options,
	encode func(mutationlog.MutationOp) ([]byte, error),
	decode func([]byte) (mutationlog.MutationOp, error),
	validate func(mutationlog.Entry) error,
	restore func(mutationlog.Entry) error,
	tip *FileWALTipJournal,
	boundarySeq uint64,
) (*mutationlog.Log, io.Closer, error) {
	if opts.WAL != nil {
		return nil, nil, errors.New("mutationlog: resumed Log cannot replace a configured WAL")
	}
	if encode == nil || decode == nil || restore == nil {
		return nil, nil, errors.New("mutationlog: FileWAL encoder, decoder, and restore callback are required")
	}
	log, owner, err := resumeFileWALLog(opts, boundarySeq, restore, func(visit func(mutationlog.Entry) error) (*FileWAL, error) {
		return ResumeFileWAL(path, encode, decode, visit)
	}, func(wal *FileWAL) error {
		if tip == nil {
			return nil
		}
		if err := tip.VerifyAndCatchUp(path, decode, validate); err != nil {
			return err
		}
		return wal.BindTipJournal(tip)
	})
	if err != nil {
		return nil, nil, err
	}
	return log, owner, nil
}

// ResumeLeasedLogFromFileWAL acquires the path lease before the first WAL
// validation pass and keeps it until the returned owner closes the Log and
// writer. The caller must discard any application state partly changed by a
// failing restore callback. A successful return proves only Log/WAL sequence
// continuity; receipt-capable serving also needs a certified graph, Store,
// clock, epoch, and origin cut.
func ResumeLeasedLogFromFileWAL(
	path string,
	opts mutationlog.Options,
	encode func(mutationlog.MutationOp) ([]byte, error),
	decode func([]byte) (mutationlog.MutationOp, error),
	restore func(mutationlog.Entry) error,
) (*mutationlog.Log, io.Closer, error) {
	lease, err := AcquireFileWALLease(path)
	if err != nil {
		return nil, nil, err
	}
	transferred := false
	defer func() {
		if !transferred {
			_ = lease.Close()
		}
	}()
	var log *mutationlog.Log
	var owner io.Closer
	err = lease.WithPath(func(canonicalPath string) error {
		var restoreErr error
		log, owner, restoreErr = ResumeLogFromFileWAL(canonicalPath, opts, encode, decode, restore)
		return restoreErr
	})
	if err != nil {
		if owner != nil {
			err = errors.Join(err, owner.Close())
		}
		return nil, nil, errors.Join(err, lease.Close())
	}
	if log == nil || owner == nil {
		missing := errors.New("mutationlog: resumed Log owner is missing")
		if owner != nil {
			missing = errors.Join(missing, owner.Close())
		}
		return nil, nil, errors.Join(missing, lease.Close())
	}
	transferred = true
	return log, &leasedFileWALLogCloser{owner: owner, lease: lease}, nil
}

// Close releases the WAL writer before the path lease, so another process
// cannot acquire the path while this Log may still append.
type leasedFileWALLogCloser struct {
	owner io.Closer
	lease *FileWALLease
}

func (c *leasedFileWALLogCloser) Close() error {
	return errors.Join(c.owner.Close(), c.lease.Close())
}

// resumeFileWALLog transfers the exact replayed writer only after its
// physical checks and Log frontier proof have succeeded.
func resumeFileWALLog(
	opts mutationlog.Options, boundary uint64, restore func(mutationlog.Entry) error,
	resume func(visit func(mutationlog.Entry) error) (*FileWAL, error), certify func(*FileWAL) error,
) (_ *mutationlog.Log, _ *resumedLogCloser, err error) {
	var wal *FileWAL
	transferred := false
	defer func() {
		if !transferred && wal != nil {
			err = errors.Join(err, wal.Close())
		}
	}()
	log, err := mutationlog.ResumeReplayed(opts, boundary, restore, func(visit func(mutationlog.Entry) error) (mutationlog.WAL, uint64, error) {
		var err error
		wal, err = resume(visit)
		if err != nil {
			return nil, 0, err
		}
		if wal == nil {
			return nil, 0, errors.New("mutationlog: resumed WAL and Log tail are required")
		}
		if wal.lastSeq < boundary {
			return nil, 0, fmt.Errorf("%w: restore boundary %d is beyond WAL frontier %d", ErrFileWALSequence, boundary, wal.lastSeq)
		}
		if err := certify(wal); err != nil {
			return nil, 0, err
		}
		return wal, wal.lastSeq, nil
	})
	if errors.Is(err, mutationlog.ErrReplaySequence) {
		return nil, nil, errors.Join(ErrFileWALSequence, err)
	}
	if err != nil {
		return nil, nil, err
	}
	transferred = true
	return log, &resumedLogCloser{log: log, wal: wal}, nil
}

// resumedLogCloser prevents callers from writing directly to the FileWAL and
// getting it ahead of the Log. Closing the Log first also waits for any active
// commit to leave the WAL before its file descriptor is released.
type resumedLogCloser struct {
	log *mutationlog.Log
	wal *FileWAL
}

func (c *resumedLogCloser) Close() error {
	return errors.Join(c.log.Close(), c.wal.Close())
}

// TipLogOwner keeps a resumed FileWAL private while exposing its owning Log's
// certified durable tip and its ordered shutdown.
type TipLogOwner interface {
	io.Closer
	TipProvenance(path string) (*FileWALTipProvenance, error)
}

func (c *resumedLogCloser) TipProvenance(path string) (*FileWALTipProvenance, error) {
	return BindTipProvenance(c.log, c.wal, path)
}
