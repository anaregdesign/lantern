package authorcustody

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/anaregdesign/lantern/core/privatefile"
)

const (
	checkpointMagic = "LNT-DATA-AUTHOR\x00\x01"
	checkpointLimit = 32 << 10
	recoveryPrefix  = ".author-recovery-"
)

func encodeCheckpoint(state State) ([]byte, error) {
	if !state.valid() {
		return nil, ErrInvalid
	}
	body, err := json.Marshal(state)
	if err != nil || len(checkpointMagic)+sha256.Size+len(body) > checkpointLimit {
		return nil, ErrInvalid
	}
	digest := sha256.Sum256(body)
	result := append([]byte(checkpointMagic), digest[:]...)
	return append(result, body...), nil
}

// The custody lease protects these fixed sibling names and bounds orphaned
// state when a process dies before publishing a recovery reservation.
func recoveryCheckpoint(path, step string) string {
	name := sha256.Sum256([]byte(filepath.Base(path)))
	return filepath.Join(filepath.Dir(path), recoveryPrefix+hex.EncodeToString(name[:])+"-"+step)
}

func writeRecoveryCheckpoint(path string, state State) error {
	raw, err := encodeCheckpoint(state)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return ErrInvalid
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := privatefile.Create(path, os.O_WRONLY)
	if err != nil {
		return err
	}
	return syncCheckpointContents(f, raw)
}

func selectRecoveryCheckpoint(from, path string, disk checkpointIO) error {
	if err := disk.rename(from, path); err != nil {
		return err
	}
	return disk.syncDir(filepath.Dir(path))
}

func readCheckpoint(path string) (State, error) {
	return readCheckpointContents(path, nil)
}

func matchPreparedCheckpoint(path string, want State) error {
	expected, err := encodeCheckpoint(want)
	if err != nil {
		return err
	}
	_, err = readCheckpointContents(path, expected)
	return err
}

// An exact prepared file was already synced before the canonical reservation
// was published. A canonical checkpoint read must settle any prior uncertain
// replacement before exposing the decoded state.
func readCheckpointContents(path string, expected []byte) (State, error) {
	var state State
	info, err := os.Lstat(path)
	if err != nil {
		return state, err
	}
	const header = len(checkpointMagic) + sha256.Size
	if !info.Mode().IsRegular() || info.Size() <= int64(header) || info.Size() > checkpointLimit {
		return state, ErrInvalid
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return state, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || privatefile.Check(f) != nil {
		return state, ErrInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, checkpointLimit+1))
	if err != nil {
		return state, err
	}
	if expected != nil {
		if !bytes.Equal(raw, expected) {
			return State{}, ErrConflict
		}
		return State{}, nil
	}
	if len(raw) <= header || len(raw) > checkpointLimit || !bytes.HasPrefix(raw, []byte(checkpointMagic)) ||
		sha256.Sum256(raw[header:]) != [32]byte(raw[len(checkpointMagic):header]) {
		return state, ErrInvalid
	}
	if err = json.Unmarshal(raw[header:], &state); err != nil {
		return State{}, ErrInvalid
	}
	// A single bounded canonical record rejects unknown fields, duplicates,
	// omissions, alternate number spellings and fixed array truncation.
	canonical, err := encodeCheckpoint(state)
	if err != nil || !bytes.Equal(canonical, raw) {
		return State{}, ErrInvalid
	}
	// A previous owner may have replaced this pathname but received an
	// uncertain sync result. Settle the exact observed bytes under the
	// exclusive lease before allowing an idempotent fence or activation.
	if err := f.Sync(); err != nil {
		return State{}, errors.Join(ErrUncertain, err)
	}
	if err := privatefile.SyncDirectory(filepath.Dir(path)); err != nil {
		return State{}, errors.Join(ErrUncertain, err)
	}
	return state, nil
}

type checkpointIO struct {
	rename  func(string, string) error
	syncDir func(string) error
}

type namedCheckpoint struct {
	slot  string
	state State
}

// prepareCustodyLocked syncs all fixed companion files before selecting the
// durable reservation. Failures before the canonical replacement leave the
// old owner authoritative and the same slots reusable on a fresh attempt.
func (o *Owner) prepareCustodyLocked(reservation State, terminals ...namedCheckpoint) error {
	if err := o.lease.WithPath(func(path string) error {
		for _, terminal := range terminals {
			if err := writeRecoveryCheckpoint(recoveryCheckpoint(path, terminal.slot), terminal.state); err != nil {
				return err
			}
		}
		staged := recoveryCheckpoint(path, recoveryReservation)
		if err := writeRecoveryCheckpoint(staged, reservation); err != nil {
			return err
		}
		if err := o.disk.syncDir(filepath.Dir(path)); err != nil {
			return err
		}
		if err := selectRecoveryCheckpoint(staged, path, o.disk); err != nil {
			o.faulted = true
			return errors.Join(ErrUncertain, err)
		}
		return nil
	}); err != nil {
		return err
	}
	o.state = reservation
	return nil
}

// selectPreparedCustodyLocked must only run after its caller proves the
// native outcome. Settlement performs no new checkpoint allocation.
func (o *Owner) selectPreparedCustodyLocked(slot string, expected State) error {
	if err := o.lease.WithPath(func(path string) error {
		prepared := recoveryCheckpoint(path, slot)
		if err := matchPreparedCheckpoint(prepared, expected); err != nil {
			return err
		}
		return selectRecoveryCheckpoint(prepared, path, o.disk)
	}); err != nil {
		o.faulted = true
		return errors.Join(ErrUncertain, err)
	}
	o.state = expected
	return nil
}

func writeCheckpoint(path string, state State, create bool, disk checkpointIO) error {
	raw, err := encodeCheckpoint(state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	var f *os.File
	if create {
		f, err = privatefile.Create(path, os.O_WRONLY)
	} else {
		f, err = privatefile.CreateTemp(dir, ".author-custody-")
	}
	if err != nil {
		return err
	}
	source := f.Name()
	if !create {
		defer func() { _ = os.Remove(source) }()
	}
	if err := syncCheckpointContents(f, raw); err != nil {
		return err
	}
	if !create {
		if err = disk.rename(source, path); err != nil {
			return err
		}
	}
	return disk.syncDir(dir)
}

func syncCheckpointContents(f *os.File, raw []byte) error {
	if n, err := f.Write(raw); err != nil || n != len(raw) {
		if err == nil {
			err = io.ErrShortWrite
		}
		return errors.Join(err, f.Close())
	}
	return errors.Join(f.Sync(), f.Close())
}
