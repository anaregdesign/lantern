package authorcustody

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CheckLocation keeps the custody checkpoint and its lease outside every
// volume that the same Graph operation may replace or restore. The caller
// must mount and retain custody independently of those volumes.
func CheckLocation(path string, replaced ...string) error {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) {
		return ErrInvalid
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	checkpoint := filepath.Join(parent, filepath.Base(path))
	for _, dir := range replaced {
		if dir == "" {
			continue
		}
		absolute, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		resolved, err := resolveLocation(absolute)
		if err != nil {
			return err
		}
		for _, file := range []string{checkpoint, checkpoint + ".lease"} {
			relative, err := filepath.Rel(resolved, file)
			if err != nil {
				return err
			}
			if relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return errors.New("data author custody must be outside the Graph, Search and Backup directories")
			}
		}
	}
	return nil
}

func resolveLocation(path string) (string, error) {
	if _, err := os.Lstat(path); err == nil {
		return filepath.EvalSymlinks(path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if filepath.Dir(path) == path {
		return "", fs.ErrNotExist
	}
	parent, err := resolveLocation(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}
