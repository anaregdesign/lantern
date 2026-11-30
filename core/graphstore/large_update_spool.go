package graphstore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

const (
	rowSortEntries = 4096
	rowSortBytes   = 4 << 20
)

type rowEdit struct {
	key string
	rowChange
}

type rowChange struct {
	value   []byte
	deleted bool
}

// rowSort coalesces writes into bounded sorted runs. Equal keys are resolved
// in favor of the newer run. Binary merges retain only a logarithmic number
// of open runs and never materialize the complete distinct key set.
type rowSort struct {
	ctx     context.Context
	dir     string
	pending map[string]rowChange
	bytes   int
	levels  []*rowRun
	run     *rowRun
}

func (s *rowSort) set(key []byte, change rowChange) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if len(key) == 0 || uint64(len(key))+uint64(len(change.value)) > uint64(storageOptions().MaxRecordBytes) {
		return ErrInvalidRow
	}
	if s.pending == nil {
		s.pending = make(map[string]rowChange)
	}
	prev, found := s.pending[string(key)]
	cost := len(key) + len(change.value) + 48
	if found {
		cost = len(change.value) - len(prev.value)
	}
	if len(s.pending) != 0 && ((!found && len(s.pending) >= rowSortEntries) || s.bytes+cost > rowSortBytes) {
		if err := s.flush(); err != nil {
			return err
		}
		cost = len(key) + len(change.value) + 48
	}
	change.value = bytes.Clone(change.value)
	s.pending[string(key)] = change
	s.bytes += cost
	return nil
}

func (s *rowSort) pendingRows() iter.Seq2[rowEdit, error] {
	return func(yield func(rowEdit, error) bool) {
		for _, key := range slices.Sorted(maps.Keys(s.pending)) {
			if err := s.ctx.Err(); err != nil {
				yield(rowEdit{}, err)
				return
			}
			if !yield(rowEdit{key, s.pending[key]}, nil) {
				return
			}
		}
	}
}

func (s *rowSort) flush() error {
	if len(s.pending) == 0 {
		return nil
	}
	run, err := s.writeRun(s.pendingRows())
	if err != nil {
		return err
	}
	clear(s.pending)
	s.bytes = 0
	for i, older := range s.levels {
		if older == nil {
			s.levels[i] = run
			return nil
		}
		s.levels[i] = nil
		run, err = s.merge(older, run)
		if err != nil {
			return err
		}
	}
	s.levels = append(s.levels, run)
	return nil
}

// seal makes the coalesced stream rewindable. Small plans that never spilled
// continue to use the resident map. More edits may be queued after a scan.
func (s *rowSort) seal() error {
	if len(s.levels) == 0 && (s.run == nil || len(s.pending) == 0) {
		return s.ctx.Err()
	}
	if err := s.flush(); err != nil {
		return err
	}
	var recent *rowRun
	for i, older := range s.levels {
		if older == nil {
			continue
		}
		s.levels[i] = nil
		if recent == nil {
			recent = older
			continue
		}
		var err error
		recent, err = s.merge(older, recent)
		if err != nil {
			return err
		}
	}
	s.levels = nil
	if s.run == nil {
		s.run = recent
		return nil
	}
	var err error
	s.run, err = s.merge(s.run, recent)
	return err
}

func (s *rowSort) rows() iter.Seq2[rowEdit, error] {
	if s.run != nil {
		return s.run.rows(s.ctx)
	}
	return s.pendingRows()
}

func (s *rowSort) close() error {
	err := s.run.close()
	for _, run := range s.levels {
		err = errors.Join(err, run.close())
	}
	return err
}

type rowRun struct {
	file *os.File
	size int64
}

func (r *rowRun) close() error {
	if r == nil {
		return nil
	}
	return r.file.Close()
}

func (s *rowSort) writeRun(rows iter.Seq2[rowEdit, error]) (_ *rowRun, err error) {
	file, err := openRowRunFile(s.dir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, file.Close())
		}
	}()
	w := bufio.NewWriter(file)
	var header [13]byte
	var size int64
	for row, err := range rows {
		if err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint32(header[:4], uint32(len(row.key)))
		binary.BigEndian.PutUint32(header[4:8], uint32(len(row.value)))
		header[8] = 0
		if row.deleted {
			header[8] = 1
		}
		checksum := crc32.Update(crc32.ChecksumIEEE(header[:9]), crc32.IEEETable, []byte(row.key))
		binary.BigEndian.PutUint32(header[9:], crc32.Update(checksum, crc32.IEEETable, row.value))
		if _, err := w.Write(header[:]); err != nil {
			return nil, err
		}
		if _, err := w.WriteString(row.key); err != nil {
			return nil, err
		}
		if _, err := w.Write(row.value); err != nil {
			return nil, err
		}
		size += int64(len(header) + len(row.key) + len(row.value))
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}
	return &rowRun{file, size}, nil
}

func openUnlinkedRowRunFile(directory string) (*os.File, error) {
	// Filesystems without unnamed files use an unlinked file outside the
	// sealed Tarp directory. The OS temp directory also supports stores
	// whose parent is managed by a different user or mounted read-only.
	file, err := os.CreateTemp(filepath.Dir(directory), ".lantern-row-plan-")
	if errors.Is(err, os.ErrPermission) || isReadOnlyPlanDir(err) {
		file, err = os.CreateTemp("", ".lantern-row-plan-")
	}
	if err != nil {
		return nil, err
	}
	if err := os.Remove(file.Name()); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func (r *rowRun) rows(ctx context.Context) iter.Seq2[rowEdit, error] {
	return func(yield func(rowEdit, error) bool) {
		input := bufio.NewReader(io.NewSectionReader(r.file, 0, r.size))
		var offset int64
		var header [13]byte
		for offset < r.size {
			if err := ctx.Err(); err != nil {
				yield(rowEdit{}, err)
				return
			}
			if _, err := io.ReadFull(input, header[:]); err != nil {
				yield(rowEdit{}, err)
				return
			}
			keyLen := int64(binary.BigEndian.Uint32(header[:4]))
			valLen := int64(binary.BigEndian.Uint32(header[4:8]))
			width := int64(len(header)) + keyLen + valLen
			if keyLen == 0 || keyLen+valLen > storageOptions().MaxRecordBytes || width > r.size-offset || header[8] > 1 || (header[8] == 1 && valLen != 0) {
				yield(rowEdit{}, ErrInvalidRow)
				return
			}
			key := make([]byte, keyLen)
			if _, err := io.ReadFull(input, key); err != nil {
				yield(rowEdit{}, err)
				return
			}
			value := make([]byte, valLen)
			if _, err := io.ReadFull(input, value); err != nil {
				yield(rowEdit{}, err)
				return
			}
			checksum := crc32.Update(crc32.ChecksumIEEE(header[:9]), crc32.IEEETable, key)
			if crc32.Update(checksum, crc32.IEEETable, value) != binary.BigEndian.Uint32(header[9:]) {
				yield(rowEdit{}, ErrInvalidRow)
				return
			}
			offset += width
			if !yield(rowEdit{string(key), rowChange{value: value, deleted: header[8] == 1}}, nil) {
				return
			}
		}
	}
}

func (s *rowSort) merge(older, newer *rowRun) (*rowRun, error) {
	merged, err := s.writeRun(func(yield func(rowEdit, error) bool) {
		nextOld, stopOld := iter.Pull2(older.rows(s.ctx))
		defer stopOld()
		nextNew, stopNew := iter.Pull2(newer.rows(s.ctx))
		defer stopNew()
		a, aErr, hasA := nextOld()
		b, bErr, hasB := nextNew()
		for hasA || hasB {
			if err := errors.Join(aErr, bErr); err != nil {
				yield(rowEdit{}, err)
				return
			}
			if !hasB || (hasA && a.key < b.key) {
				if !yield(a, nil) {
					return
				}
				a, aErr, hasA = nextOld()
				continue
			}
			if hasA && a.key == b.key {
				a, aErr, hasA = nextOld()
			}
			if !yield(b, nil) {
				return
			}
			b, bErr, hasB = nextNew()
		}
	})
	err = errors.Join(err, older.close(), newer.close())
	if err != nil {
		return nil, errors.Join(err, merged.close())
	}
	return merged, nil
}
