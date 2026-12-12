package authorcustody

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/anaregdesign/lantern/core/filewal"
	"github.com/anaregdesign/lantern/core/privatefile"
)

// Owner holds the same exclusive path lease for serving, stopped-node
// maintenance, and recovery. The caller must keep it through its final native
// data publication or admission barrier and release it last at shutdown.
type Owner struct {
	mu           sync.Mutex
	lease        *filewal.FileWALLease
	disk         checkpointIO
	state        State
	liveIntent   bool
	liveRecovery bool
	faulted      bool
	closed       bool
}

// CreateUnenrolled is explicit create-only provisioning. It pins the identity
// and establishes custody but cannot authorize any Original until a first
// verified history is selected.
func CreateUnenrolled(path string, identity Identity) (*Owner, error) {
	return open(path, identity.Digest(), &identity)
}

// Open resumes the existing independent record. It never initializes missing
// custody or substitutes a different identity. Call CheckActive with the
// actual recovered data cut before granting serving authority.
func Open(path string, identity Identity) (*Owner, error) {
	return OpenBound(path, identity.Digest())
}

// OpenBound opens custody pinned to the independently selected Graph marker.
func OpenBound(path string, digest [32]byte) (*Owner, error) {
	return open(path, digest, nil)
}

func open(path string, digest [32]byte, create *Identity) (*Owner, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || digest == ([32]byte{}) ||
		strings.HasPrefix(strings.ToLower(filepath.Base(path)), recoveryPrefix) {
		return nil, ErrInvalid
	}
	lease, err := filewal.AcquireFileWALLease(path)
	if err != nil {
		return nil, err
	}
	owner := &Owner{lease: lease, disk: checkpointIO{rename: os.Rename, syncDir: privatefile.SyncDirectory}}
	err = lease.WithPath(func(canonical string) error {
		if create != nil {
			owner.state = State{Version: stateVersion, Revision: 1, Identity: *create, Phase: Unenrolled}
			return writeCheckpoint(canonical, owner.state, true, owner.disk)
		}
		state, err := readCheckpoint(canonical)
		if err != nil {
			return err
		}
		if state.Identity.Digest() != digest {
			return ErrConflict
		}
		owner.state = state
		return nil
	})
	if err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	return owner, nil
}

func (o *Owner) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil
	}
	o.closed = true
	return o.lease.Close()
}

func (o *Owner) readyLocked() error {
	if o.closed {
		return ErrClosed
	}
	if o.faulted {
		return ErrUncertain
	}
	return nil
}

// State returns an observation, without authority to resume from this record
// alone. In-process uncertainty is surfaced instead of returning stale state.
func (o *Owner) State() (State, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return State{}, err
	}
	return o.state.clone(), nil
}

func (o *Owner) persistLocked(state State) error {
	if o.state.Revision == math.MaxUint64 {
		return ErrInvalid
	}
	state.Revision = o.state.Revision + 1
	if !state.valid() {
		return ErrInvalid
	}
	if err := o.lease.WithPath(func(path string) error {
		return writeCheckpoint(path, state, false, o.disk)
	}); err != nil {
		o.faulted = true
		return errors.Join(ErrUncertain, err)
	}
	o.state = state
	return nil
}

func (o *Owner) checkActiveLocked(epoch Epoch, observed Cut) error {
	if err := o.readyLocked(); err != nil {
		return err
	}
	switch o.state.Phase {
	case Frozen:
		return ErrFrozen
	case Active:
		if o.state.Pending != nil {
			return ErrPending
		}
	default:
		return ErrPending
	}
	if epoch != o.state.Epoch || !observed.covers(o.state.Acknowledged, o.state.Identity) {
		return ErrConflict
	}
	return nil
}

// CheckActive joins independent custody to the actual selected data cut. It
// does not sample current time or replace the caller's live certificate check.
func (o *Owner) CheckActive(epoch Epoch, observed Cut) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.checkActiveLocked(epoch, observed)
}

// Begin durably reserves one exact intent, before attempting the native write.
func (o *Owner) Begin(epoch Epoch, before Cut, intent Intent) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.checkActiveLocked(epoch, before); err != nil {
		return err
	}
	if o.state.Revision > math.MaxUint64-2 || !intent.valid(o.state.Identity, before) {
		return ErrInvalid
	}
	state := o.state
	state.Acknowledged = before.publication()
	state.Pending = &intent
	state.Revision++
	if err := o.prepareCustodyLocked(state,
		namedCheckpoint{slot: recoveryBefore, state: settledOriginal(state, state.Acknowledged)},
		namedCheckpoint{slot: recoveryAfterImage, state: settledOriginal(state, intent.After)},
	); err != nil {
		return err
	}
	o.liveIntent = true
	return nil
}

// Commit acknowledges the exact durable intent selected by the data store.
// For recovery after Open, digest must come from validated native commit
// evidence. The previous cut or a next sequence alone proves no outcome.
func (o *Owner) Commit(digest [32]byte, observed Cut) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return err
	}
	state := o.state
	if state.Phase != Active || state.Pending == nil || state.Pending.Digest != digest ||
		observed.publication() != state.Pending.After {
		return ErrConflict
	}
	if err := o.selectPreparedCustodyLocked(recoveryAfterImage, settledOriginal(state, state.Pending.After)); err != nil {
		return err
	}
	o.liveIntent = false
	return nil
}

// Abort settles a definitely unapplied live attempt. On reopen the same old
// data bytes cannot distinguish definite refusal from rollback after a commit,
// so an interrupted owner cannot use this operation.
func (o *Owner) Abort(digest [32]byte, unchanged Cut) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.readyLocked(); err != nil {
		return err
	}
	state := o.state
	if state.Phase != Active || state.Pending == nil || !o.liveIntent ||
		state.Pending.Digest != digest || unchanged.publication() != state.Acknowledged {
		return ErrConflict
	}
	if err := o.selectPreparedCustodyLocked(recoveryBefore, settledOriginal(state, state.Acknowledged)); err != nil {
		return err
	}
	o.liveIntent = false
	return nil
}

func settledOriginal(state State, cut Cut) State {
	state.Pending = nil
	state.Acknowledged = cut
	state.Revision++
	return state
}
