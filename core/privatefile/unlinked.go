package privatefile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

var errSiblingVolume = errors.New("privatefile: unnamed scratch unavailable without a same-filesystem sibling")

// OpenUnlinkedOnVolume uses unnamed storage on the anchor filesystem when
// supported. Otherwise createSibling must exclusively create an empty file
// in the supplied parent. base is the resolved anchor directory's basename.
func OpenUnlinkedOnVolume(directory string, createSibling func(parent, base string) (*os.File, error)) (*os.File, error) {
	path, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	anchor, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	spool, err := openUnnamed(anchor)
	if spool == nil && err == nil {
		spool, err = OpenUnlinkedSibling(anchor, createSibling)
	}
	return finishOpen(spool, errors.Join(err, anchor.Close()))
}

// OpenUnlinkedSibling opens the fallback on the anchor filesystem and unlinks its
// name before returning. anchor must be open at its resolved absolute path.
func OpenUnlinkedSibling(anchor *os.File, createSibling func(parent, base string) (*os.File, error)) (*os.File, error) {
	path := filepath.Dir(anchor.Name())
	if path == anchor.Name() {
		return nil, errSiblingVolume
	}
	parent, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	spool, err := claimSibling(anchor, parent, createSibling)
	return finishOpen(spool, errors.Join(err, parent.Close()))
}

func claimSibling(anchor, parent *os.File, createSibling func(parent, base string) (*os.File, error)) (*os.File, error) {
	p, err := parent.Stat()
	if err != nil {
		return nil, err
	}
	if !p.IsDir() || runtime.GOOS != "windows" && p.Mode().Perm()&0022 != 0 && p.Mode()&os.ModeSticky == 0 {
		return nil, errors.New("privatefile: scratch requires a protected parent directory")
	}
	a, err := anchor.Stat()
	if err != nil {
		return nil, err
	}
	named, err := os.Lstat(anchor.Name())
	if err != nil {
		return nil, err
	}
	if !a.IsDir() || !os.SameFile(a, named) {
		return nil, errors.New("privatefile: scratch anchor changed identity")
	}
	if os.SameFile(a, p) {
		return nil, errSiblingVolume
	}
	if err := CheckSameVolume(anchor, parent); err != nil {
		return nil, err
	}
	// A pre-unlink exit may leave an empty sibling, never a Tarp entry.
	spool, err := createSibling(parent.Name(), filepath.Base(anchor.Name()))
	if err != nil {
		return nil, fmt.Errorf("claim private scratch sibling: %w", err)
	}
	path := spool.Name()
	f, fileErr := spool.Stat()
	entry, nameErr := os.Lstat(path)
	if fileErr != nil || nameErr != nil || !os.SameFile(f, entry) {
		return finishOpen(spool, errors.Join(errors.New("privatefile: scratch sibling changed identity"), fileErr, nameErr))
	}
	if err := os.Remove(path); err != nil {
		return finishOpen(spool, fmt.Errorf("unlink private scratch sibling: %w", err))
	}
	return finishOpen(spool, CheckSameVolume(anchor, spool))
}

func finishOpen(spool *os.File, err error) (*os.File, error) {
	if err != nil && spool != nil {
		return nil, errors.Join(err, spool.Close())
	}
	return spool, err
}
