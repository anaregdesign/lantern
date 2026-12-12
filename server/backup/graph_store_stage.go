package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"

	"github.com/anaregdesign/lantern/core/storage/scratch"
)

type graphBackupStage struct {
	path     string
	identity os.FileInfo
	root     *os.Root
	lease    *scratch.VolumeLease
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

func (s *graphBackupStage) reserveImage(ctx context.Context, budget *scratch.VolumeBudget, imageBytes uint64) error {
	if err := s.checkName(); err != nil {
		return err
	}
	if budget == nil {
		return nil
	}
	if imageBytes == 0 || imageBytes > math.MaxUint64-maxGraphCutBytes {
		return errors.New("backup: invalid encoded image size")
	}
	dir, err := s.root.Open(".")
	if err != nil {
		return err
	}
	s.lease, err = budget.Reserve(ctx, dir, imageBytes+maxGraphCutBytes, 1)
	return errors.Join(err, dir.Close())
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

func (b *Backupper) reclaimGraphStage() error {
	s := b.stage
	if s == nil {
		return nil
	}
	if err := s.reclaim(b.fs.removeStage); err != nil {
		return err
	}
	b.releaseGraphStage()
	return nil
}

func (s *graphBackupStage) reclaim(remove func(string) error) error {
	err := s.checkName()
	switch {
	case err == nil:
		err = remove(s.path)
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
	return nil
}

func (b *Backupper) releaseGraphStage() {
	s := b.stage
	if err := s.close(); err != nil {
		b.logger.Warn("backup: close released staging directory", "stage", s.path, "err", err)
	}
	b.stage = nil
}

func (s *graphBackupStage) close() (err error) {
	if s.root != nil {
		err = s.root.Close()
		s.root = nil
	}
	s.lease.Release()
	s.lease = nil
	return err
}
