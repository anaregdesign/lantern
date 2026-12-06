package graphstore

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

const sourceSurvivorRecordBytes = rowcodec.SourceIdentitySize + sourceSize

type sourceSurvivorRecord [sourceSurvivorRecordBytes]byte

func (record *sourceSurvivorRecord) set(id SourceID, source Source) error {
	kind, identity, err := id.diskIdentity()
	if err != nil {
		return err
	}
	record[0] = kind
	copy(record[1:rowcodec.SourceIdentitySize], identity[:])
	copy(record[rowcodec.SourceIdentitySize:], encodeSource(source))
	return nil
}

// sourceSurvivorSpool owns one already ordered, anonymous operation file. All
// section leases are held together until its file closes.
type sourceSurvivorSpool struct {
	db       *DB
	file     *os.File
	leases   []*scratch.VolumeLease
	size     int64
	poisoned bool
}

type sourceSurvivorSection struct {
	spool  *sourceSurvivorSpool
	offset int64
	count  uint64
	digest [sha256.Size]byte
}

type sourceSurvivorScan func(func(SourceID, Source) error) error

func (s *sourceSurvivorSpool) append(ctx context.Context, db *DB, section sourceSurvivorSection, scan sourceSurvivorScan) (_ *sourceSurvivorSection, err error) {
	defer func() {
		if err != nil {
			s.poisoned = true
		}
	}()
	if s.poisoned || s.db != nil && s.db != db {
		return nil, ErrInvalidRow
	}
	newFile := s.file == nil
	if newFile {
		file, err := rowrun.OpenAnonymousRunFile(db.planDir)
		if err != nil {
			return nil, sourceSurvivorScratchError(ctx, err)
		}
		s.db, s.file = db, file
	}
	bytes := section.count * sourceSurvivorRecordBytes
	if volume := db.VolumeBudget(); volume != nil {
		connection, err := s.file.SyscallConn()
		if err != nil {
			return nil, sourceSurvivorScratchError(ctx, err)
		}
		var files uint64
		if newFile {
			files = 1
		}
		lease, err := volume.ReserveConnection(ctx, connection, bytes, files)
		if err != nil {
			return nil, sourceSurvivorScratchError(ctx, err)
		}
		s.leases = append(s.leases, lease)
	}
	section.spool, section.offset = s, s.size
	writer := bufio.NewWriter(s.file)
	fingerprint := sha256.New()
	var record sourceSurvivorRecord
	var count uint64
	if err := scan(func(id SourceID, source Source) error {
		if count == section.count {
			return fmt.Errorf("%w: Source suffix grew during preparation", ErrInvalidRow)
		}
		if err := record.set(id, source); err != nil {
			return err
		}
		if _, err := writer.Write(record[:]); err != nil {
			return sourceSurvivorScratchError(ctx, err)
		}
		fingerprint.Write(record[:])
		count++
		return nil
	}); err != nil {
		return nil, err
	}
	var got [sha256.Size]byte
	fingerprint.Sum(got[:0])
	if count != section.count || got != section.digest {
		return nil, fmt.Errorf("%w: Source suffix changed during preparation", ErrInvalidRow)
	}
	if err := writer.Flush(); err != nil {
		return nil, sourceSurvivorScratchError(ctx, err)
	}
	s.size += int64(bytes)
	return &section, nil
}

func (s *sourceSurvivorSection) visit(ctx context.Context, visit func(SourceID, Source) error) error {
	if s.spool.file == nil || s.spool.poisoned {
		return fmt.Errorf("%w: Source survivor spool no longer owns its sealed section", ErrInvalidRow)
	}
	reader := bufio.NewReader(io.NewSectionReader(s.spool.file, s.offset, int64(s.count*sourceSurvivorRecordBytes)))
	fingerprint := sha256.New()
	var record sourceSurvivorRecord
	for range s.count {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.ReadFull(reader, record[:]); err != nil {
			return sourceSurvivorScratchError(ctx, err)
		}
		fingerprint.Write(record[:])
		id, err := sourceIdentity(record[0], [24]byte(record[1:rowcodec.SourceIdentitySize]))
		if err != nil || id.ContribID == ([24]byte{}) {
			return sourceSurvivorScratchError(ctx, ErrInvalidRow)
		}
		source, err := id.decode(record[rowcodec.SourceIdentitySize:])
		if err != nil {
			return sourceSurvivorScratchError(ctx, err)
		}
		if err := visit(id, source); err != nil {
			return err
		}
	}
	var got [sha256.Size]byte
	fingerprint.Sum(got[:0])
	if got != s.digest {
		return sourceSurvivorScratchError(ctx, ErrInvalidRow)
	}
	return ctx.Err()
}

func (s *sourceSurvivorSpool) Close() error {
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	for _, lease := range s.leases {
		lease.Release()
	}
	s.leases = nil
	return err
}

func sourceSurvivorScratchError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &tarp.OpError{
		Operation: "prepare Source survivor spool", Phase: "scratch", Outcome: tarp.NotApplied,
		Err: errors.Join(ErrRowRunScratchBudget, err),
	}
}
