package authorcustody

import (
	"bytes"
	"crypto/sha256"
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

func readCheckpoint(path string) (State, error) {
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
	if n, err := f.Write(raw); err != nil || n != len(raw) {
		if err == nil {
			err = io.ErrShortWrite
		}
		return errors.Join(err, f.Close())
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if !create {
		if err = disk.rename(source, path); err != nil {
			return err
		}
	}
	return disk.syncDir(dir)
}
