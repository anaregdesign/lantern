//go:build linux || darwin

package dataruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const originScratchImage = "image"

var (
	errOriginScratchIdentity = errors.New("private Origin scratch entry changed identity")
	errOriginScratchVolume   = errors.New("file-backed Origin recovery requires an external scratch sibling on the GraphStore filesystem")
)

func originScratchSibling(base string) string {
	digest := sha256.Sum256([]byte(base))
	return fmt.Sprintf("%s%x", originScratchWorkPrefix, digest[:16])
}

func (s *originScratchFiles) open(ctx context.Context, graphPath string) (*os.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.closeErr != nil {
		return nil, s.closeErr
	}
	if s.closed {
		return nil, os.ErrClosed
	}
	if s.pending != nil {
		if err := s.reclaim(); err != nil {
			return nil, err
		}
	}
	const directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY
	graph, err := openOriginScratchAt(nil, graphPath, directoryFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = graph.Close() }()
	open := s.openAnonymous
	if open == nil {
		open = openAnonymousOriginFile
	}
	if file, err := open(graph); file != nil || err != nil {
		return file, err
	}
	return s.openSibling(graph)
}

func (s *originScratchFiles) openSibling(graph *os.File) (file *os.File, result error) {
	parent, err := openOriginScratchAt(nil, filepath.Dir(graph.Name()), unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	base := filepath.Base(graph.Name())
	work := &originScratchWorkspace{parent: parent, name: originScratchSibling(base)}
	defer func() {
		if s.pending == work {
			return
		}
		if err := work.close(); err != nil {
			if file != nil {
				err = errors.Join(err, file.Close())
				file = nil
			}
			s.closeErr = err
			result = errors.Join(result, err)
		}
	}()
	dev, err := verifyOriginScratchParent(graph, parent, base)
	if err != nil {
		return nil, err
	}
	// Only the process that exclusively made this directory can reclaim it.
	// A fixed sibling fences unknown or abandoned entries across reopen.
	if err := unix.Mkdirat(int(parent.Fd()), work.name, 0700); err != nil {
		return nil, &os.PathError{Op: "claim private Origin scratch", Path: filepath.Join(parent.Name(), work.name), Err: err}
	}
	work.dir, err = openOriginScratchAt(parent, work.name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	var status unix.Stat_t
	if err := unix.Fstat(int(work.dir.Fd()), &status); err != nil {
		return nil, err
	}
	if uint64(status.Dev) != dev || status.Uid != uint32(os.Geteuid()) || status.Mode&0077 != 0 {
		return nil, errOriginScratchIdentity
	}
	if err := checkOriginScratchEntry(parent, work.name, status); err != nil {
		return nil, err
	}
	s.pending = work
	work.file, err = openOriginScratchAt(work.dir, originScratchImage, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := work.remove(s.unlink); err != nil {
		return nil, err
	}
	s.pending = nil
	file, work.file = work.file, nil
	return file, nil
}

func verifyOriginScratchParent(graph, parent *os.File, base string) (uint64, error) {
	var db, sibling unix.Stat_t
	var dbFS, siblingFS unix.Statfs_t
	if err := errors.Join(unix.Fstat(int(graph.Fd()), &db), unix.Fstat(int(parent.Fd()), &sibling),
		unix.Fstatfs(int(graph.Fd()), &dbFS), unix.Fstatfs(int(parent.Fd()), &siblingFS)); err != nil {
		return 0, err
	}
	if db.Dev != sibling.Dev || dbFS.Fsid != siblingFS.Fsid || db.Ino == sibling.Ino {
		return 0, errOriginScratchVolume
	}
	if sibling.Mode&0022 != 0 && sibling.Mode&unix.S_ISVTX == 0 {
		return 0, errors.New("parent permits replacing private Origin scratch workspaces")
	}
	return uint64(sibling.Dev), checkOriginScratchEntry(parent, base, db)
}

func openOriginScratchAt(dir *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, path := unix.AT_FDCWD, name
	if dir != nil {
		fd, path = int(dir.Fd()), filepath.Join(dir.Name(), name)
	}
	opened, err := unix.Openat(fd, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return nil, &os.PathError{Op: "open Origin scratch", Path: path, Err: err}
	}
	return os.NewFile(uintptr(opened), path), nil
}

func checkOriginScratchEntry(parent *os.File, name string, owned unix.Stat_t) error {
	var named unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if owned.Dev != named.Dev || owned.Ino != named.Ino || owned.Mode&unix.S_IFMT != named.Mode&unix.S_IFMT {
		return errOriginScratchIdentity
	}
	return nil
}

func (w *originScratchWorkspace) remove(unlink func(*os.File, string) error) error {
	var directory unix.Stat_t
	if err := unix.Fstat(int(w.dir.Fd()), &directory); err != nil {
		return err
	}
	if directory.Uid != uint32(os.Geteuid()) || directory.Mode&0077 != 0 {
		return errOriginScratchIdentity
	}
	if err := checkOriginScratchEntry(w.parent, w.name, directory); err != nil {
		return err
	}
	if w.file != nil {
		var status unix.Stat_t
		if err := unix.Fstat(int(w.file.Fd()), &status); err != nil {
			return err
		}
		if status.Dev != directory.Dev || status.Mode&unix.S_IFMT != unix.S_IFREG || status.Size != 0 || status.Nlink > 1 {
			return errOriginScratchIdentity
		}
		if status.Nlink != 0 {
			if err := checkOriginScratchEntry(w.dir, originScratchImage, status); err != nil {
				return err
			}
			if unlink == nil {
				unlink = func(dir *os.File, name string) error { return unix.Unlinkat(int(dir.Fd()), name, 0) }
			}
			if err := unlink(w.dir, originScratchImage); err != nil {
				return fmt.Errorf("unlink empty Origin scratch: %w", err)
			}
			if err := unix.Fstat(int(w.file.Fd()), &status); err != nil {
				return err
			}
			if status.Nlink != 0 {
				return errOriginScratchIdentity
			}
		}
	}
	if err := checkOriginScratchEntry(w.parent, w.name, directory); err != nil {
		return err
	}
	return unix.Unlinkat(int(w.parent.Fd()), w.name, unix.AT_REMOVEDIR)
}

func (w *originScratchWorkspace) close() (result error) {
	for _, file := range []*os.File{w.file, w.dir, w.parent} {
		if file != nil {
			result = errors.Join(result, file.Close())
		}
	}
	return result
}

func (s *originScratchFiles) reclaim() error {
	work := s.pending
	if err := work.remove(s.unlink); err != nil {
		return err
	}
	s.pending = nil
	s.closeErr = work.close()
	return s.closeErr
}

func (s *originScratchFiles) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.pending == nil {
		return s.closeErr
	}
	work := s.pending
	s.pending = nil
	s.closeErr = errors.Join(work.remove(s.unlink), work.close())
	return s.closeErr
}
