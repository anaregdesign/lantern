package graphstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// sourceCandidate owns unpublished Source incarnations in the active
// generation. Every physical chunk is itself ordinary durable inactive debt.
// The live owner exists only until the fresh attempt publishes or aborts.
type sourceCandidate struct {
	db                      *DB
	generation, incarnation uint64
	scopes                  uint64 // guarded by db.mu
}

// sourceCandidateScope identifies the complete prewritten pairs for one Edge.
type sourceCandidateScope struct {
	owner *sourceCandidate
	debt  sourceRetirementDebt
}

// BeginEdgeSourceCandidate reserves one incarnation for a reversible fresh
// operation whose Source copy cannot fit in a single staged apply. The caller
// closes the returned budget after settlement or abort. A stopped process
// leaves all recorded pairs with ordinary inactive retirement custody.
func (db *DB) BeginEdgeSourceCandidate(ctx context.Context) (*EdgeSourceRetirementBudget, error) {
	owner, err := db.beginEdgeSourceCandidate(ctx)
	if err != nil {
		return nil, err
	}
	return &EdgeSourceRetirementBudget{candidate: owner}, nil
}

func (db *DB) beginEdgeSourceCandidate(ctx context.Context) (*sourceCandidate, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	head := db.head
	if db.sourceCandidate != nil || db.staging != nil {
		return nil, ErrSourceRetirementPending
	}
	// A previously abandoned build is ordinary retirement debt, including
	// after reopen. Finish it before admitting another physical copy.
	if head.sourceRetirement != 0 {
		db.requestReclamation()
		return nil, ErrSourceRetirementPending
	}
	// Reserve a revision permanently so no subsequent ordinary writer can
	// allocate this same incarnation, even if the attempt never copies a row.
	if err := head.advance(); err != nil {
		return nil, err
	}
	if err := db.commit(head, &tarp.WriteBatch{}); err != nil {
		return nil, err
	}
	owner := &sourceCandidate{db: db, generation: head.active, incarnation: head.revision}
	db.sourceCandidate = owner
	return owner, nil
}

func (c *sourceCandidate) close() {
	db := c.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.sourceCandidate == c {
		db.sourceCandidate = nil
		db.requestReclamation()
	}
}

func (c *sourceCandidate) checkLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.db.available(); err != nil {
		return err
	}
	if c.db.sourceCandidate != c || c.db.head.active != c.generation {
		return ErrGenerationChanged
	}
	return nil
}

// CheckSourceRetirementCapacity covers all scopes selected by this operation.
// A candidate swaps its prewritten inactive descriptors for the old scopes;
// only the remaining new descriptors take additional ledger slots.
func (b *EdgeSourceRetirementBudget) CheckSourceRetirementCapacity(ctx context.Context, view *ReadView, scopes int) error {
	if b == nil || b.candidate == nil {
		return view.CheckSourceRetirementCapacity(ctx, scopes)
	}
	c := b.candidate
	db := c.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := c.checkLocked(ctx); err != nil {
		return err
	}
	if view.db != db || view.Generation != c.generation {
		return ErrGenerationChanged
	}
	if scopes < 0 || uint64(scopes) > sourceRetirementMaximumScopes {
		return ErrSourceRetirementPending
	}
	if uint64(scopes) < c.scopes {
		return ErrInvalidManifest
	}
	snap, err := db.raw.Snapshot()
	if err != nil {
		return err
	}
	defer func() { _ = snap.Close() }()
	ledger, err := readSourceRetirementLedger(ctx, snap, db.head)
	if err != nil {
		return err
	}
	if uint64(scopes)-c.scopes > sourceRetirementMaximumScopes-ledger.scopes {
		return ErrSourceRetirementPending
	}
	return ctx.Err()
}

func (c *sourceCandidate) capture(ctx context.Context, selected EdgeSourceSelection, rawRevision uint64,
	scan sourceSurvivorScan,
) (*sourceCandidateScope, error) {
	scope := &sourceCandidateScope{owner: c, debt: sourceRetirementDebt{
		edge: selected.pair, incarnation: c.incarnation, lastOrdinal: selected.header.edge.LastOrdinal,
	}}
	edits := make([]tarp.StagedMutation, 0, 2*sourceRetirementPagePairs+2)
	var pairs, bytes uint64
	flush := func() error {
		if pairs == 0 {
			return nil
		}
		if err := scope.appendPage(ctx, selected, rawRevision, edits, pairs, bytes); err != nil {
			return err
		}
		clear(edits)
		edits, pairs, bytes = edits[:0], 0, 0
		return nil
	}
	if err := scan(func(id SourceID, source Source) error {
		tuple, err := scopedSourceTuple(selected.pair, c.incarnation, id)
		if err != nil {
			return err
		}
		primary, err := tuple.PrimaryKey()
		if err != nil {
			return err
		}
		order, err := tuple.OrderKey(source.HLC)
		if err != nil {
			return err
		}
		value := encodeSource(source)
		if _, err := rowSize(c.generation, primary, value); err != nil {
			return err
		}
		if _, err := rowSize(c.generation, order, nil); err != nil {
			return err
		}
		size := uint64(len(primary) + len(value) + len(order))
		if pairs != 0 && (pairs >= sourceRetirementPagePairs || bytes+size > sourceRetirementPageBytes) {
			if err := flush(); err != nil {
				return err
			}
		}
		edits = append(edits, tarp.StagedMutation{Key: primary, Value: value}, tarp.StagedMutation{Key: order})
		pairs++
		bytes += size
		return nil
	}); err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if scope.debt.pairs == 0 {
		return nil, nil
	}
	return scope, nil
}

func (s *sourceCandidateScope) appendPage(ctx context.Context, selected EdgeSourceSelection, rawRevision uint64,
	edits []tarp.StagedMutation, pairs, encodedBytes uint64,
) error {
	c, db := s.owner, s.owner.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := c.checkLocked(ctx); err != nil {
		return err
	}
	if db.lastRawRevision.Load() != rawRevision {
		return ErrGenerationChanged
	}
	snap, err := db.raw.Snapshot()
	if err != nil {
		return err
	}
	defer func() { _ = snap.Close() }()
	current, err := readEdgeSourceSelection(ctx, db, snap, selected.pair)
	if err != nil || !current.found || current.header != selected.header {
		if err != nil {
			return err
		}
		return ErrGenerationChanged
	}
	ledger, err := readSourceRetirementLedger(ctx, snap, db.head)
	if err != nil {
		return err
	}
	if ledger.generation != 0 && ledger.generation != c.generation {
		return ErrSourceRetirementPending
	}
	nextDebt := s.debt
	if ledger.pairs > math.MaxUint64-pairs || ledger.encodedBytes > math.MaxUint64-encodedBytes ||
		nextDebt.pairs > math.MaxUint64-pairs || nextDebt.encodedBytes > math.MaxUint64-encodedBytes {
		return ErrInvalidManifest
	}
	nextDebt.pairs += pairs
	nextDebt.encodedBytes += encodedBytes
	record, err := nextDebt.descriptor()
	if err != nil {
		return err
	}
	first := s.debt.pairs == 0
	previous, err := tarpstorage.GraphRecords.Read(ctx, snap, record.Key, retirementRecordAdmission)
	if first {
		if err == nil {
			return fmt.Errorf("%w: Source candidate scope staged twice", ErrInvalidManifest)
		}
		if !errors.Is(err, tarp.ErrNotFound) {
			return err
		}
		if ledger.scopes == sourceRetirementMaximumScopes {
			return ErrSourceRetirementPending
		}
		ledger.scopes++
	} else {
		if err != nil {
			return err
		}
		if !bytes.Equal(previous, encodeRetirementCounts(s.debt.lastOrdinal, s.debt.pairs, s.debt.encodedBytes)) {
			return ErrInvalidManifest
		}
	}
	ledger.generation = c.generation
	ledger.pairs += pairs
	ledger.encodedBytes += encodedBytes
	key, err := sourceRetirementPrefix(c.generation)
	if err != nil {
		return err
	}
	// These rows are unselected bookkeeping. Incarnation reservation advanced
	// the application revision once. Each chunk gets its own Tarp sequence,
	// and the physical backup digest includes the rows and their ledger.
	next := db.head
	next.sourceRetirement = c.generation
	edits = append(edits, tarp.StagedMutation{Key: key, Value: ledger.encode()}, tarp.StagedMutation{Key: record.Key, Value: record.Value})
	if err := db.commitSourceRetirementPage(ctx, next, edits); err != nil {
		return err
	}
	if first {
		c.scopes++
	}
	s.debt = nextDebt
	db.setSourceRetirementSample(ledger.sourceRetirementSample)
	return nil
}

func (s *sourceCandidateScope) visit(ctx context.Context, visit func(SourceID, Source) error) error {
	db := s.owner.db
	db.mu.Lock()
	if err := s.owner.checkLocked(ctx); err != nil {
		db.mu.Unlock()
		return err
	}
	snap, err := db.raw.Snapshot()
	db.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() { _ = snap.Close() }()
	prefix, err := rowcodec.SourceScopePrefix(s.debt.edge, rowcodec.SourceOrderFamily, s.debt.incarnation)
	if err != nil {
		return err
	}
	var seen uint64
	fold := edgeSourceFold{visit: func(id SourceID, source Source) error {
		if seen == s.debt.pairs || id.ContribID == ([24]byte{}) {
			return ErrInvalidManifest
		}
		seen++
		return visit(id, source)
	}}
	if err := fold.scanRange(ctx, snap, prefix, prefixBounds(prefix), s.debt.lastOrdinal, nil); err != nil {
		return err
	}
	if seen != s.debt.pairs {
		return ErrInvalidManifest
	}
	return nil
}
