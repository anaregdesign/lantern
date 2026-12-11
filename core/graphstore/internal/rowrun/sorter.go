// Package rowrun sorts and coalesces byte-keyed edits for a bounded storage update.
package rowrun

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

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/core/storage/scratch"
)

const (
	maxPendingEntries = 4096
	maxPendingBytes   = 4 << 20
	pendingEntryBytes = 48
	runFilePrefix     = ".lantern-row-plan-"

	// EditHeaderBytes counts the fixed framing and checksum of each edit.
	EditHeaderBytes = 13
)

// Edit is a row's final value or deletion.
type Edit struct {
	Key     string
	Value   []byte
	Deleted bool
}

type rowChange struct {
	value   []byte
	deleted bool
}

type filePlacement uint8

const (
	explicitDirectory filePlacement = iota + 1
	strictStorageRoot
)

// Sorter coalesces writes into bounded sorted runs. Equal keys are resolved
// in favor of the newer run. Binary merges retain only a logarithmic number
// of open runs and never materialize the complete distinct key set.
type Sorter struct {
	ctx              context.Context
	maxRecordBytes   int64
	dir              string
	placement        filePlacement
	prepareDirectory func() error
	workspace        *Workspace
	byteLease        *ByteLease
	pending          map[string]rowChange
	bytes            int
	levels           []*rowRun
	run              *rowRun
}

// New uses directory for temporary runs and bounds each scratch record.
// A supplied workspace owns the sorter's open files and observes its encoded bytes.
func New(ctx context.Context, directory string, maxRecordBytes int64, workspace *Workspace) *Sorter {
	return &Sorter{ctx: ctx, dir: directory, maxRecordBytes: maxRecordBytes, workspace: workspace}
}

// UseByteLease binds a serial producer's scratch lease before it writes.
func (s *Sorter) UseByteLease(lease *ByteLease) {
	s.byteLease = lease
}

// NewInDirectory keeps every run in the explicitly supplied scratch directory.
// An optional preparation callback runs before the first file open.
func NewInDirectory(ctx context.Context, directory string, maxRecordBytes int64, workspace *Workspace, prepareDirectory func() error) *Sorter {
	return &Sorter{
		ctx: ctx, dir: directory, maxRecordBytes: maxRecordBytes, workspace: workspace,
		placement: explicitDirectory, prepareDirectory: prepareDirectory,
	}
}

// NewAtStorageRoot never creates a named run in the storage root or moves
// the run to a different filesystem. Spilling opens an anonymous file or
// exclusively creates and unlinks a sibling before writing.
func NewAtStorageRoot(ctx context.Context, directory string, maxRecordBytes int64, workspace *Workspace) *Sorter {
	return &Sorter{
		ctx: ctx, dir: directory, maxRecordBytes: maxRecordBytes, workspace: workspace,
		placement: strictStorageRoot,
	}
}

// Set adds the next edit for a byte key. The sorter retains its own value.
func (s *Sorter) Set(key, value []byte, deleted bool) error {
	change := rowChange{value: value, deleted: deleted}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if len(key) == 0 || uint64(len(key))+uint64(len(change.value)) > uint64(s.maxRecordBytes) {
		return rowcodec.ErrInvalidRow
	}
	if s.pending == nil {
		s.pending = make(map[string]rowChange)
	}
	prev, found := s.pending[string(key)]
	cost := len(key) + len(change.value) + pendingEntryBytes
	if found {
		cost = len(change.value) - len(prev.value)
	}
	if len(s.pending) != 0 && ((!found && len(s.pending) >= maxPendingEntries) || s.bytes+cost > maxPendingBytes) {
		if err := s.flush(); err != nil {
			return err
		}
		cost = len(key) + len(change.value) + pendingEntryBytes
	}
	change.value = bytes.Clone(change.value)
	s.pending[string(key)] = change
	s.bytes += cost
	return nil
}

func (s *Sorter) pendingRows() iter.Seq2[Edit, error] {
	return func(yield func(Edit, error) bool) {
		for _, key := range slices.Sorted(maps.Keys(s.pending)) {
			if err := s.ctx.Err(); err != nil {
				yield(Edit{}, err)
				return
			}
			change := s.pending[key]
			if !yield(Edit{Key: key, Value: change.value, Deleted: change.deleted}, nil) {
				return
			}
		}
	}
}

func (s *Sorter) flush() error {
	if len(s.pending) == 0 {
		return nil
	}
	// Replace the resident per-entry allowance with the on-disk frame.
	encoded := uint64(s.bytes - (pendingEntryBytes-EditHeaderBytes)*len(s.pending))
	run, err := s.writeRun(s.pendingRows(), encoded)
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
	if s.workspace != nil && s.workspace.maxLevels != 0 && len(s.levels) == s.workspace.maxLevels {
		// The carry has consumed every level. Keep the merged oldest run
		// at the top so later flushes stay newer and the stack never grows.
		s.levels[len(s.levels)-1] = run
	} else {
		s.levels = append(s.levels, run)
	}
	return nil
}

// Seal makes the coalesced stream rewindable. Small plans that never spilled
// continue to use the resident map. More edits may be queued after a scan.
func (s *Sorter) Seal() error {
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

// Spilled reports whether any edits have spilled to a file-backed run.
func (s *Sorter) Spilled() bool { return s.run != nil || len(s.levels) != 0 }

// VisitPending visits keys and presence flags while the plan is in memory.
func (s *Sorter) VisitPending(visit func(key string, present bool)) {
	for key, change := range s.pending {
		visit(key, !change.deleted)
	}
}

// Rows iterates over the current sealed plan in byte-key order.
func (s *Sorter) Rows() iter.Seq2[Edit, error] {
	if s.run != nil {
		return s.run.rows(s.ctx, s.maxRecordBytes)
	}
	return s.pendingRows()
}

// Close releases any temporary files owned by the plan.
func (s *Sorter) Close() error {
	err := s.run.close()
	for _, run := range s.levels {
		err = errors.Join(err, run.close())
	}
	return err
}

type rowRun struct {
	file      *os.File
	size      int64
	workspace *Workspace
	byteLease *ByteLease
	volume    *scratch.VolumeLease
	encoded   uint64
}

func (r *rowRun) Write(raw []byte) (int, error) {
	if r.volume != nil && uint64(len(raw)) > r.encoded-uint64(r.size) {
		return 0, ErrByteLeaseExceeded
	}
	if r.byteLease != nil {
		if err := r.byteLease.reserve(uint64(len(raw))); err != nil {
			return 0, err
		}
	}
	n, err := r.file.Write(raw)
	if r.byteLease != nil {
		r.byteLease.release(uint64(len(raw) - n))
	}
	r.size += int64(n)
	if r.workspace != nil && n != 0 {
		r.workspace.written(n)
	}
	return n, err
}

func (r *rowRun) close() error {
	if r == nil {
		return nil
	}
	err := r.file.Close()
	r.volume.Release()
	if r.byteLease != nil {
		r.byteLease.release(uint64(r.size))
		r.byteLease = nil
	}
	if r.workspace != nil {
		r.workspace.close(r.size)
		r.workspace = nil
	}
	return err
}

func (s *Sorter) writeRun(rows iter.Seq2[Edit, error], encoded uint64) (_ *rowRun, err error) {
	if s.byteLease != nil && s.byteLease.Limit == 0 {
		return nil, ErrByteLease
	}
	if s.workspace != nil {
		if err := s.workspace.reserveOpen(); err != nil {
			return nil, err
		}
	}
	file, err := s.openRunFile()
	if s.workspace != nil {
		s.workspace.finishOpen(err == nil)
	}
	if err != nil {
		return nil, err
	}
	run := &rowRun{file: file, workspace: s.workspace, byteLease: s.byteLease, encoded: encoded}
	defer func() {
		if err != nil {
			err = errors.Join(err, run.close())
		}
	}()
	run.volume, err = s.byteLease.admitFile(s.ctx, file, s.workspace, encoded)
	if err != nil {
		return nil, err
	}
	w := bufio.NewWriter(run)
	var header [EditHeaderBytes]byte
	for row, err := range rows {
		if err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint32(header[:4], uint32(len(row.Key)))
		binary.BigEndian.PutUint32(header[4:8], uint32(len(row.Value)))
		header[8] = 0
		if row.Deleted {
			header[8] = 1
		}
		checksum := crc32.Update(crc32.ChecksumIEEE(header[:9]), crc32.IEEETable, []byte(row.Key))
		binary.BigEndian.PutUint32(header[9:], crc32.Update(checksum, crc32.IEEETable, row.Value))
		if _, err := w.Write(header[:]); err != nil {
			return nil, err
		}
		if _, err := w.WriteString(row.Key); err != nil {
			return nil, err
		}
		if _, err := w.Write(row.Value); err != nil {
			return nil, err
		}
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}
	return run, nil
}

func (s *Sorter) openRunFile() (*os.File, error) {
	if s.placement == strictStorageRoot {
		return privatefile.OpenUnlinkedOnVolume(s.dir, func(parent, _ string) (*os.File, error) {
			return privatefile.CreateTemp(parent, runFilePrefix)
		})
	}
	if s.prepareDirectory != nil {
		if err := s.prepareDirectory(); err != nil {
			return nil, err
		}
		s.prepareDirectory = nil
	}
	return openRowRunFile(s.dir, s.placement == explicitDirectory)
}

// OpenAnonymousRunFile opens unlinked scratch storage using the same
// directory and platform rules as a sort run. The caller owns its file lease.
func OpenAnonymousRunFile(directory string) (*os.File, error) {
	return openRowRunFile(directory, false)
}

func openUnlinkedRowRunFile(directory string, exact bool) (*os.File, error) {
	// Filesystems without unnamed files use an unlinked file outside the
	// sealed Tarp directory. The OS temp directory also supports stores
	// whose parent is managed by a different user or mounted read-only.
	if !exact {
		directory = filepath.Dir(directory)
	}
	file, err := privatefile.CreateTemp(directory, runFilePrefix)
	if !exact && (errors.Is(err, os.ErrPermission) || isReadOnlyPlanDir(err)) {
		file, err = privatefile.CreateTemp(os.TempDir(), runFilePrefix)
	}
	if err != nil {
		return nil, err
	}
	// privatefile opens with share-delete access on Windows. Delete the
	// name before writing any rows, or clean up the empty candidate.
	if err := os.Remove(file.Name()); err != nil {
		return nil, errors.Join(err, file.Close(), os.Remove(file.Name()))
	}
	return file, nil
}

func (r *rowRun) rows(ctx context.Context, maxRecordBytes int64) iter.Seq2[Edit, error] {
	return func(yield func(Edit, error) bool) {
		input := bufio.NewReader(io.NewSectionReader(r.file, 0, r.size))
		var offset int64
		var header [EditHeaderBytes]byte
		for offset < r.size {
			if err := ctx.Err(); err != nil {
				yield(Edit{}, err)
				return
			}
			if _, err := io.ReadFull(input, header[:]); err != nil {
				yield(Edit{}, err)
				return
			}
			keyLen := int64(binary.BigEndian.Uint32(header[:4]))
			valLen := int64(binary.BigEndian.Uint32(header[4:8]))
			width := int64(len(header)) + keyLen + valLen
			if keyLen == 0 || keyLen+valLen > maxRecordBytes || width > r.size-offset || header[8] > 1 || (header[8] == 1 && valLen != 0) {
				yield(Edit{}, rowcodec.ErrInvalidRow)
				return
			}
			key := make([]byte, keyLen)
			if _, err := io.ReadFull(input, key); err != nil {
				yield(Edit{}, err)
				return
			}
			value := make([]byte, valLen)
			if _, err := io.ReadFull(input, value); err != nil {
				yield(Edit{}, err)
				return
			}
			checksum := crc32.Update(crc32.ChecksumIEEE(header[:9]), crc32.IEEETable, key)
			if crc32.Update(checksum, crc32.IEEETable, value) != binary.BigEndian.Uint32(header[9:]) {
				yield(Edit{}, rowcodec.ErrInvalidRow)
				return
			}
			offset += width
			if !yield(Edit{Key: string(key), Value: value, Deleted: header[8] == 1}, nil) {
				return
			}
		}
	}
}

func (s *Sorter) merge(older, newer *rowRun) (*rowRun, error) {
	merged, err := s.writeRun(func(yield func(Edit, error) bool) {
		nextOld, stopOld := iter.Pull2(older.rows(s.ctx, s.maxRecordBytes))
		defer stopOld()
		nextNew, stopNew := iter.Pull2(newer.rows(s.ctx, s.maxRecordBytes))
		defer stopNew()
		a, aErr, hasA := nextOld()
		b, bErr, hasB := nextNew()
		for hasA || hasB {
			if err := errors.Join(aErr, bErr); err != nil {
				yield(Edit{}, err)
				return
			}
			if !hasB || (hasA && a.Key < b.Key) {
				if !yield(a, nil) {
					return
				}
				a, aErr, hasA = nextOld()
				continue
			}
			if hasA && a.Key == b.Key {
				a, aErr, hasA = nextOld()
			}
			if !yield(b, nil) {
				return
			}
			b, bErr, hasB = nextNew()
		}
	}, uint64(older.size)+uint64(newer.size))
	err = errors.Join(err, older.close(), newer.close())
	if err != nil {
		return nil, errors.Join(err, merged.close())
	}
	return merged, nil
}
