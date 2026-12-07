package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"syscall"

	"github.com/anaregdesign/lantern/core/storage/scratch"
)

type graphBackupStage struct {
	path     string
	identity os.FileInfo
	root     *os.Root
	budget   *scratch.VolumeBudget
	lease    *scratch.VolumeLease

	imageBytes uint64
	retryErr   error
}

func (s *graphBackupStage) pin() error {
	info, err := os.Lstat(s.path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("backup: private stage is not a directory")
	}
	s.identity = info
	root, err := os.OpenRoot(s.path)
	if err != nil {
		return err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(opened, info) {
		return errors.Join(err, errors.New("backup: private stage identity changed while opening"), root.Close())
	}
	s.root = root
	return nil
}

func (s *graphBackupStage) checkName() error {
	info, err := os.Lstat(s.path)
	if err != nil {
		return err
	}
	if s.identity == nil || !os.SameFile(info, s.identity) {
		return errors.New("backup: private stage name does not identify the owned directory")
	}
	return nil
}

func (s *graphBackupStage) requireEmpty(reclaimIdentity os.FileInfo) error {
	dir, err := s.root.Open(".")
	if err != nil {
		return err
	}
	names, readErr := dir.Readdirnames(1)
	if readErr == io.EOF {
		readErr = nil
	}
	if len(names) != 0 {
		readErr = errors.Join(readErr, errors.New("backup: owned stage still contains unpublished data"))
	} else if reclaimIdentity != nil && errors.Is(readErr, fs.ErrNotExist) {
		// Linux may return ENOENT instead of EOF after rmdir. Prove unlink
		// on this descriptor; a missing pathname does not prove reclamation.
		info, statErr := dir.Stat()
		if statErr != nil {
			readErr = errors.Join(readErr, statErr)
		} else if info.IsDir() && os.SameFile(info, reclaimIdentity) && backupDirectoryUnlinked(info) {
			readErr = nil
		}
	}
	return errors.Join(readErr, dir.Close())
}

func (s *graphBackupStage) acquireImage(ctx context.Context, dir syscall.RawConn, imageBytes uint64) (func(), error) {
	if err := s.checkName(); err != nil {
		return nil, err
	}
	if s.imageBytes == 0 {
		if imageBytes == 0 || imageBytes > math.MaxUint64-maxGraphCutBytes {
			return nil, errors.New("backup: invalid encoded image size")
		}
		if s.budget != nil {
			lease, err := s.budget.ReserveConnection(ctx, dir, imageBytes+maxGraphCutBytes, 1)
			if err != nil {
				return nil, err
			}
			s.lease = lease
		}
		s.imageBytes = imageBytes
	} else {
		if s.retryErr != nil {
			return nil, s.retryErr
		}
		if s.imageBytes != imageBytes {
			return nil, errors.New("backup: native retry changed encoded image size")
		}
		if s.lease != nil {
			if err := s.lease.CheckConnection(dir); err != nil {
				return nil, err
			}
		}
	}
	s.retryErr = errors.New("backup: native image attempt has not finished")
	return func() {
		// Tarp may retry a source repair on the same capture. Reuse the
		// charge only after the last inner directory and any image are gone.
		s.retryErr = s.requireEmpty(nil)
	}, nil
}

func (b *Backupper) reclaimGraphStage() error {
	s := b.stage
	if s == nil {
		return nil
	}
	err := s.checkName()
	switch {
	case err == nil:
		err = b.fs.removeStage(s.path)
	case errors.Is(err, fs.ErrNotExist):
		err = nil
	}
	// A missing name need not mean the original directory was removed.
	if err == nil && s.root != nil {
		err = s.requireEmpty(s.identity)
	}
	if err != nil {
		return fmt.Errorf("%w %q: %w", ErrStagingCleanup, s.path, err)
	}
	b.releaseGraphStage()
	return nil
}

func (b *Backupper) releaseGraphStage() {
	s := b.stage
	if s.root != nil {
		if err := s.root.Close(); err != nil {
			b.logger.Warn("backup: close released staging directory", "stage", s.path, "err", err)
		}
	}
	s.lease.Release()
	b.stage = nil
}
