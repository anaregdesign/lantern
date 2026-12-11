package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

// UpdateRows commits a graph mutation and its application records together.
// If a single Tarp batch cannot hold the result, it stages the distinct
// postimage across segments. prepare may be called again on the same snapshot
// if its writes exceed a single batch.
// It must only stage rows and return the same postimage on each invocation.
func (db *DB) UpdateRows(ctx context.Context, prepare func(uint64, *tarp.Snapshot, Writer) error) error {
	return db.UpdateRowsWithApplyWindow(ctx, prepare, nil)
}

// RowApplyWindow names the unchanged active preimage just before and after an
// ordinary Tarp Apply attempt. The callback runs under the GraphStore writer
// lock and must not acquire that lock. An oversized fallback has no window.
type RowApplyWindow func(generation, revision uint64, active bool)

// RowWriteCut identifies a GraphStore generation and its logical revision.
type RowWriteCut struct {
	Generation, Revision uint64
}

// RowCommitCheck rechecks publication authority against the selected preimage
// and exact target under the writer gate. It can be called again after a definite batch refusal.
// The checker must never enter the GraphStore writer gate.
type RowCommitCheck func(before, target RowWriteCut, snapshot *tarp.Snapshot) error

// RowWriteHooks bracket the selecting operation under the same writer gate.
// Acknowledge may inspect the actual selected cut after the native commit. Its
// failure fences GraphStore as a committed interruption.
type RowWriteHooks struct {
	Check       RowCommitCheck
	Acknowledge func(selected RowWriteCut, snapshot *tarp.Snapshot) error
}

// UpdateRowsWithApplyWindow has UpdateRows' publication semantics and exposes
// its ordinary synchronous Apply window without acquiring another read pin.
func (db *DB) UpdateRowsWithApplyWindow(ctx context.Context, prepare func(uint64, *tarp.Snapshot, Writer) error, window RowApplyWindow) error {
	return db.updateRows(ctx, prepare, window, TombstoneWitnesses{}, nil, rowUpdateLimits{})
}

// UpdateRowsWithVertexTombstoneWitness couples the selected D4 postimage to
// this successful write. A certified expected witness is required to match
// the exact writer cut before prepare runs. Failed writes return no witness.
// An unmarked writer cut has a zero witness.
func (db *DB) UpdateRowsWithVertexTombstoneWitness(ctx context.Context,
	prepare func(uint64, *tarp.Snapshot, Writer) error, window RowApplyWindow, expected VertexTombstoneWitness,
) (VertexTombstoneWitness, error) {
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, prepare, window, TombstoneWitnesses{Vertex: expected})
	return published.Vertex, err
}

// UpdateRowsWithTombstoneWitnesses guards the independent applied cuts
// before the writer runs and returns their exact committed postimages.
func (db *DB) UpdateRowsWithTombstoneWitnesses(ctx context.Context,
	prepare func(uint64, *tarp.Snapshot, Writer) error, window RowApplyWindow, expected TombstoneWitnesses,
) (TombstoneWitnesses, error) {
	var published TombstoneWitnesses
	if err := db.updateRows(ctx, prepare, window, expected, &published, rowUpdateLimits{}); err != nil {
		return TombstoneWitnesses{}, err
	}
	return published, nil
}

// UpdateRowsWithScratchBudget bounds the encoded sort-run bytes for a reversible
// writer. The ordinary batch and in-memory coalescer consume no scratch.
// Zero disables the limit. A bound volume budget also covers the Tarp staged
// input file. A certified expected cut returns its postimage.
func (db *DB) UpdateRowsWithScratchBudget(ctx context.Context,
	prepare func(uint64, *tarp.Snapshot, Writer) error, window RowApplyWindow, expected TombstoneWitnesses, scratchBytes uint64,
) (TombstoneWitnesses, error) {
	return db.UpdateRowsChecked(ctx, prepare, window, expected, scratchBytes, RowWriteHooks{})
}

// UpdateRowsChecked calls check before the selecting storage operation for
// ordinary, coalesced and staged writes. A checked write preserves the active
// generation. Its admission limit cannot trigger a whole-generation copy.
func (db *DB) UpdateRowsChecked(ctx context.Context,
	prepare func(uint64, *tarp.Snapshot, Writer) error, window RowApplyWindow, expected TombstoneWitnesses, scratchBytes uint64, hooks RowWriteHooks,
) (TombstoneWitnesses, error) {
	var published TombstoneWitnesses
	var witness *TombstoneWitnesses
	if expected.Certified() {
		witness = &published
	}
	err := db.updateRows(ctx, prepare, window, expected, witness, rowUpdateLimits{scratchBytes: scratchBytes, hooks: hooks})
	if err != nil {
		return TombstoneWitnesses{}, err
	}
	return published, nil
}

type rowUpdateLimits struct {
	scratchBytes uint64
	hooks        RowWriteHooks
	// A finite page derives its lease from the checked edits and refuses a
	// whole-generation copy if the staged writer reaches a limit.
	finitePage bool
}

func (db *DB) updateRows(ctx context.Context, prepare func(uint64, *tarp.Snapshot, Writer) error, window RowApplyWindow,
	expected TombstoneWitnesses, published *TombstoneWitnesses, limits rowUpdateLimits,
) (result error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return err
	}
	checked := limits.hooks.Check != nil || limits.hooks.Acknowledge != nil
	if checked {
		before := db.head.revision
		defer func() { result = db.finishCheckedRows(before, limits.hooks, result) }()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	snap, err := db.raw.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Close()
	sizer, err := db.rowBatchSizer()
	if err != nil {
		return err
	}
	batch := boundedUpdate{
		generation: db.head.active, sizer: sizer, ctx: ctx, snapshot: snap, db: db,
		sourceRetirementPreparation: sourceRetirementPreparation{ctx: ctx, snapshot: snap, head: db.head},
	}
	var charge rowRunCharge
	chargeScratch := limits.scratchBytes != 0 || limits.finitePage
	if chargeScratch {
		batch.charge = &charge
	}
	if published != nil {
		revision, err := readVertexTombstoneRevision(ctx, snap, db.head.active)
		if err != nil {
			return err
		}
		before := db.vertexTombstoneWitness(db.lineage, revision)
		if expected.Vertex.Certified() && expected.Vertex != before {
			return fmt.Errorf("%w: Vertex tombstone writer cut differs from applied witness", ErrInvalidRow)
		}
		batch.deadlines[vertexDeadlineIndex].revision, batch.deadlines[vertexDeadlineIndex].checked = revision, true
		if expected.Contribution.Certified() {
			revision, err := tombstoneDeadlineIndexes[contributionDeadlineIndex].revision(ctx, snap, db.head.active)
			if err != nil {
				return err
			}
			before := db.contributionTombstoneWitness(db.lineage, revision)
			if expected.Contribution != before {
				return fmt.Errorf("%w: Contribution tombstone writer cut differs from applied witness", ErrInvalidRow)
			}
			batch.deadlines[contributionDeadlineIndex].revision, batch.deadlines[contributionDeadlineIndex].checked = revision, true
		}
		if expected.Edge.Certified() {
			before, err := db.readEdgeFloorWitness(ctx, snap, db.head.active, db.lineage)
			if err != nil {
				return err
			}
			if expected.Edge != before {
				return fmt.Errorf("%w: Edge floor writer cut differs from applied witness", ErrInvalidRow)
			}
			batch.deadlines[edgeDeadlineIndex].revision, batch.deadlines[edgeDeadlineIndex].checked = before.revision, true
			batch.edgeCensus = EdgeFloorCensus{Barriers: before.barriers, Tombstones: before.tombstones}
		}
	}
	if err := prepare(db.head.active, snap, &batch); err != nil {
		return err
	}
	retirementRow, retirement, err := batch.finalizeSourceRetirement()
	if err != nil {
		return err
	}
	if retirementRow.Key != nil {
		batch.put(retirementRow.Key, retirementRow.Value)
	}
	// The exact first preparation was charged through its last primary edit.
	// The lease's derived bound already covers the following output families.
	batch.charge = nil
	if !batch.oversized && batch.err == nil {
		if err := batch.finishSourceCensus(db.head.revision + 1); err != nil {
			return err
		}
	}
	batch.sourceCensus = nil
	if !batch.oversized && batch.err == nil {
		if err := batch.finishTombstoneDeadlines(ctx, snap); err != nil {
			return err
		}
	}
	if published != nil {
		published.Vertex = db.vertexTombstoneWitness(db.lineage, batch.deadlines[vertexDeadlineIndex].revision)
		published.Contribution = db.contributionTombstoneWitness(db.lineage, batch.deadlines[contributionDeadlineIndex].revision)
		published.Edge = db.edgeTombstoneWitness(db.lineage, batch.deadlines[edgeDeadlineIndex].revision, batch.edgeCensus)
	}
	if !batch.oversized && batch.err == nil {
		if err := batch.topology.Apply(ctx, snap, db.head.active, &batch); err != nil {
			return err
		}
	}
	if batch.err != nil {
		return batch.err
	}
	if batch.batch.Len() == 0 && !batch.oversized {
		return nil
	}
	next := db.head
	if err := next.advance(); err != nil {
		return err
	}
	if retirement.ledger.generation != 0 {
		next.sourceRetirement = retirement.ledger.generation
		sample := retirement.ledger.sourceRetirementSample
		defer func() {
			// All row publication paths acknowledge the same head. This also
			// accounts for a committed write whose scratch cleanup then fails.
			if db.head.revision == next.revision && db.head.sourceRetirement == next.sourceRetirement {
				db.setSourceRetirementSample(sample)
				db.requestReclamation()
			}
		}()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !batch.oversized {
		if err := db.checkRowCommit(snap, next, limits.hooks.Check); err != nil {
			return err
		}
		if err := db.commitRowsWithApplyWindow(next, &batch.batch, batch.graphBytes, window); !exceedsBatchCapacity(err) {
			return err
		}
	}
	batch.batch = tarp.WriteBatch{}
	batch.topology = topology.Changes{}
	batch.deadlines = [len(tombstoneDeadlineIndexes)]boundedDeadlineUpdate{}
	plan := newRowUpdate(ctx, db.head.active, db.planDir, &db.rowRunFiles)
	plan.db, plan.snapshot = db, snap
	plan.check = limits.hooks.Check
	plan.sourceRetirementPreparation = sourceRetirementPreparation{ctx: ctx, snapshot: snap, head: db.head}
	stagedAttempted := false
	if chargeScratch {
		// This writer gate covers every user of rowRunFiles. One lease
		// covers the primary sorter, both derived sorters and merge overlap.
		// A denied lease still permits coalescing entirely in memory.
		allowance := charge.finish()
		if charge.overflow || limits.scratchBytes != 0 && allowance > limits.scratchBytes {
			allowance = 0
		}
		plan.useByteLease(&rowrun.ByteLease{Limit: allowance, Volume: db.volumeBudget.Load()})
	}
	defer func() {
		if err := plan.sorter.Close(); err != nil {
			if result == nil && db.head.revision == next.revision {
				result = db.observeWrite(&tarp.OpError{Operation: "update graph rows", Phase: "cleanup", Outcome: tarp.Committed, Err: err})
			} else {
				result = errors.Join(result, err)
			}
		}
		plan.byteLease.CloseVolume()
		if errors.Is(result, ErrRowRunScratchBudget) || errors.Is(result, rowrun.ErrByteLeaseExceeded) {
			result = &tarp.OpError{Operation: "update graph rows", Phase: "scratch", Outcome: tarp.NotApplied, Err: result}
		}
		if stagedAttempted {
			result = classifyStagedSourceCopyLimit(result, retirement.copiesSurvivors)
		}
	}()
	if err := prepare(db.head.active, snap, &plan); err != nil {
		return err
	}
	if plan.err != nil {
		return plan.err
	}
	row, repeated, err := plan.finalizeSourceRetirement()
	if err != nil {
		return err
	}
	if repeated != retirement {
		return fmt.Errorf("%w: repeated preparation selected another Source retirement", ErrInvalidManifest)
	}
	if row.Key != nil {
		if err := plan.sorter.Set(row.Key, row.Value, false); err != nil {
			return err
		}
	}
	if err := plan.sorter.Seal(); err != nil {
		return err
	}
	if err := plan.finishSourceCensus(ctx, next.revision); err != nil {
		return err
	}
	if err := plan.sorter.Seal(); err != nil {
		return err
	}
	if err := plan.finishTombstoneDeadlines(ctx, snap, db.planDir); err != nil {
		return err
	}
	if published != nil {
		published.Vertex = db.vertexTombstoneWitness(db.lineage, plan.deadlineRevisions[vertexDeadlineIndex])
		published.Contribution = db.contributionTombstoneWitness(db.lineage, plan.deadlineRevisions[contributionDeadlineIndex])
		published.Edge = db.edgeTombstoneWitness(db.lineage, plan.deadlineRevisions[edgeDeadlineIndex], plan.edgeCensus)
	}
	if err := plan.sorter.Seal(); err != nil {
		return err
	}
	if err := plan.finishTopology(ctx, snap, db.planDir); err != nil {
		return err
	}
	if err := plan.sorter.Seal(); err != nil {
		return err
	}
	// Try the distinct postimage before going through disk staging.
	applied, err := db.applyCoalescedRows(ctx, snap, next, &plan)
	if err != nil || applied {
		return err
	}
	stagedAttempted = true
	err = db.commitStagedRows(ctx, snap, next, &plan)
	if !checked && !limits.finitePage && retirement.ledger.generation == 0 && canReplaceStagedLimit(err) {
		if plan.byteLease != nil && plan.byteLease.Volume != nil {
			// Full-generation copy has a different publication footprint.
			return errors.Join(ErrRowRunScratchBudget, err)
		}
		return db.replaceRows(ctx, snap, &plan, next)
	}
	return err
}

func (db *DB) rowBatchSizer() (tarp.WriteBatchSizer, error) {
	sizer := db.raw.WriteBatchSizer()
	// The application manifest is appended to every ordinary commit.
	err := sizer.Add(uint64(len(manifestKey)), uint64(len(db.head.encode())))
	return sizer, err
}

func (db *DB) applyCoalescedRows(ctx context.Context, snap *tarp.Snapshot, next manifest, plan *rowUpdate) (bool, error) {
	sizer, err := db.rowBatchSizer()
	if err != nil {
		return false, err
	}
	for row, err := range plan.effectiveRows(ctx, snap) {
		if err != nil {
			return false, err
		}
		if err := sizer.Add(uint64(len(row.Key)), uint64(len(row.Value))); err != nil {
			if canCoalesce(err) {
				return false, nil
			}
			return false, err
		}
	}
	var batch tarp.WriteBatch
	var graphBytes uint64
	for row, err := range plan.effectiveRows(ctx, snap) {
		if err != nil {
			return false, err
		}
		if row.Key[0] == 'G' {
			graphBytes += uint64(len(row.Key)) + uint64(len(row.Value)) + 48
		}
		if row.Deleted {
			batch.Delete([]byte(row.Key))
		} else {
			batch.Put([]byte(row.Key), row.Value)
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := db.checkRowCommit(snap, next, plan.check); err != nil {
		return false, err
	}
	err = db.commitRows(next, &batch, graphBytes)
	if exceedsBatchCapacity(err) {
		return false, nil
	}
	return true, err
}

func canCoalesce(err error) bool {
	limit, ok := err.(*tarp.BatchLimitError)
	return ok && (limit.Kind == tarp.BatchRecordBytesLimit || limit.Kind == tarp.BatchInputCountLimit)
}

func exceedsBatchCapacity(err error) bool {
	// Apply returns this validation error directly, before publishing any
	// records. An OpError carries its own publication outcome and must be
	// returned to the caller intact.
	limit, ok := err.(*tarp.BatchLimitError)
	return ok && limit.Kind == tarp.BatchRecordBytesLimit
}

func (db *DB) commitRowsWithApplyWindow(next manifest, batch *tarp.WriteBatch, graphBytes uint64, window RowApplyWindow) error {
	if window != nil {
		generation, revision := db.head.active, db.head.revision
		defer window(generation, revision, false)
		window(generation, revision, true)
	}
	return db.commitRows(next, batch, graphBytes)
}

func (db *DB) checkRowCommit(snap *tarp.Snapshot, next manifest, check RowCommitCheck) error {
	if check != nil {
		before := RowWriteCut{Generation: db.head.active, Revision: db.head.revision}
		target := RowWriteCut{Generation: next.active, Revision: next.revision}
		if err := check(before, target, snap); err != nil {
			return &tarp.OpError{Operation: "update graph rows", Phase: "admission", Outcome: tarp.NotApplied, Err: err}
		}
	}
	return nil
}

func (db *DB) finishCheckedRows(before uint64, hooks RowWriteHooks, result error) error {
	if result != nil {
		var native *tarp.OpError
		if db.head.revision == before && db.available() == nil && !errors.As(result, &native) {
			// No checked write can switch generation. A healthy unchanged
			// head proves an error while preparing or restaging applied nothing.
			return &tarp.OpError{Operation: "update graph rows", Phase: "prepare", Outcome: tarp.NotApplied, Err: result}
		}
		return result
	}
	if hooks.Acknowledge == nil || db.head.revision == before {
		return nil
	}
	snapshot, err := db.raw.Snapshot()
	if err == nil {
		selected := RowWriteCut{Generation: db.head.active, Revision: db.head.revision}
		err = errors.Join(hooks.Acknowledge(selected, snapshot), snapshot.Close())
	}
	if err != nil {
		return db.observeWrite(&tarp.OpError{Operation: "update graph rows", Phase: "acknowledge", Outcome: tarp.Committed, Err: err})
	}
	return nil
}

func (db *DB) commitRows(next manifest, batch *tarp.WriteBatch, graphBytes uint64) error {
	if err := db.commit(next, batch); err != nil {
		return err
	}
	db.graphInput += graphBytes
	return nil
}

// The graph writer gate stays held through spooling and publication. The
// manifest, graph rows and service rows advance together without a generation
// change, so already pinned views and generation-scoped consumers still work.
func (db *DB) commitStagedRows(ctx context.Context, snap *tarp.Snapshot, next manifest, plan *rowUpdate) error {
	db.interruptKeyOrder()
	manifestEdit := tarp.StagedMutation{Key: []byte(manifestKey), Value: next.encode()}
	rows := plan.sorter.Rows()
	prepared := prepareStagedRows(ctx, snap, rows, manifestEdit, db.segmentTarget)
	var check func() error
	if plan.check != nil {
		check = func() error { return db.checkRowCommit(snap, next, plan.check) }
	}
	if err := db.applyStagedChecked(ctx, prepared.mutations(rows, manifestEdit), check); err != nil {
		return err
	}
	db.setCommittedHead(next)
	db.graphInput += prepared.graphBytes
	return nil
}

const stagedDeleteBlockSize = 1024

// stagedRows keeps only the ordinals of surviving Deletes in the already
// sealed run. Missing keys can vastly outnumber the staged entry limit.
// At most MaxStagedApplyEntries plus one Delete is needed to replay the
// first hard input refusal. No row body or additional run is retained here.
type stagedRows struct {
	deletes     []*[stagedDeleteBlockSize]uint64
	deleteCount int
	rows        uint64
	graphBytes  uint64
	terminal    error
}

func prepareStagedRows(ctx context.Context, snap *tarp.Snapshot, source iter.Seq2[rowrun.Edit, error],
	manifestEdit tarp.StagedMutation, segmentTarget uint64,
) stagedRows {
	var prepared stagedRows
	var shape stagedShape
	manifestPending := true
	for row, err := range source {
		if err != nil {
			prepared.terminal = err
			break
		}
		if row.Deleted {
			present, err := rowExists(ctx, snap, row.Key)
			if err != nil {
				prepared.terminal = err
				break
			}
			if !present {
				prepared.rows++
				continue
			}
			index := prepared.deleteCount % stagedDeleteBlockSize
			if index == 0 {
				prepared.deletes = append(prepared.deletes, new([stagedDeleteBlockSize]uint64))
			}
			prepared.deletes[len(prepared.deletes)-1][index] = prepared.rows
			prepared.deleteCount++
		}
		prepared.rows++
		if manifestPending && manifestKey < row.Key {
			if err := shape.add(manifestEdit, segmentTarget); err != nil {
				prepared.terminal = err
				break
			}
			manifestPending = false
		}
		if row.Key[0] == 'G' {
			prepared.graphBytes += uint64(len(row.Key)) + uint64(len(row.Value)) + stagedInputRecordHeaderBytes
		}
		if err := shape.add(tarp.StagedMutation{Key: []byte(row.Key), Value: row.Value, Delete: row.Deleted}, segmentTarget); err != nil {
			prepared.terminal = err
			break
		}
	}
	return prepared
}

// mutations replays the prepared prefix, including the first over-limit
// record if present. The existing input consumers still report their own
// earlier capacity or space refusal. A terminal read error belongs at the
// same point in the stream as it did during preparation.
func (p stagedRows) mutations(source iter.Seq2[rowrun.Edit, error], manifestEdit tarp.StagedMutation) iter.Seq2[tarp.StagedMutation, error] {
	return func(yield func(tarp.StagedMutation, error) bool) {
		var position uint64
		var deletion int
		manifestPending := true
		for row, err := range source {
			if position == p.rows {
				break
			}
			if err != nil {
				yield(tarp.StagedMutation{}, err)
				return
			}
			ordinal := position
			position++
			if row.Deleted {
				if deletion == p.deleteCount || p.deletes[deletion/stagedDeleteBlockSize][deletion%stagedDeleteBlockSize] != ordinal {
					continue
				}
				deletion++
			}
			if manifestPending && manifestKey < row.Key {
				if !yield(manifestEdit, nil) {
					return
				}
				manifestPending = false
			}
			if !yield(tarp.StagedMutation{Key: []byte(row.Key), Value: row.Value, Delete: row.Deleted}, nil) {
				return
			}
		}
		if position != p.rows || deletion != p.deleteCount {
			yield(tarp.StagedMutation{}, errors.New("graphstore: staged row plan changed before replay"))
			return
		}
		if p.terminal != nil {
			yield(tarp.StagedMutation{}, p.terminal)
			return
		}
		if manifestPending {
			yield(manifestEdit, nil)
		}
	}
}

const (
	stagedInputRecordHeaderBytes = 48 // Tarp's encoded DATA record header.
	stagedSegmentHeaderBytes     = 64
)

type stagedShape struct {
	bytes, segments, tail uint64
	count                 int
}

func (s *stagedShape) add(row tarp.StagedMutation, target uint64) error {
	if s.count == tarp.MaxStagedApplyEntries {
		return &tarp.BatchLimitError{
			Kind: tarp.BatchInputCountLimit, Index: -1, Actual: uint64(s.count + 1), Limit: tarp.MaxStagedApplyEntries,
		}
	}
	width := stagedInputRecordHeaderBytes + uint64(len(row.Key))
	if !row.Delete {
		width += uint64(len(row.Value))
	}
	if width > tarp.MaxStagedApplyBytes-s.bytes {
		return &tarp.BatchLimitError{
			Kind: tarp.BatchRecordBytesLimit, Index: s.count, Actual: s.bytes + width, Limit: tarp.MaxStagedApplyBytes,
		}
	}
	// Packing every record gives an upper bound: skipping absent Deletes
	// can only improve the packing of the remaining ordered records.
	if s.segments == 0 || s.tail+width > target {
		s.segments++
		s.tail = stagedSegmentHeaderBytes
	}
	s.tail += width
	s.bytes += width
	s.count++
	return nil
}

func measureStagedInput(mutations iter.Seq2[tarp.StagedMutation, error], target uint64) (stagedShape, error) {
	var shape stagedShape
	for row, err := range mutations {
		if err != nil {
			return stagedShape{}, err
		}
		if err := shape.add(row, target); err != nil {
			return stagedShape{}, &tarp.OpError{Operation: "apply staged", Phase: "input", Outcome: tarp.NotApplied, Err: err}
		}
	}
	return shape, nil
}

func canReplaceStagedLimit(err error) bool {
	// A second publication is permitted only for a definite staged limit
	// with successful cleanup.
	op, ok := err.(*tarp.OpError)
	if !ok || op.Outcome != tarp.NotApplied || errors.Is(err, tarp.ErrUnhealthy) || errors.Is(err, tarp.ErrCommitUncertain) ||
		errors.Is(err, scratch.ErrVolumeBudget) || errors.Is(err, ErrRowRunScratchBudget) {
		return false
	}
	return op.Phase == "input" && canCoalesce(op.Err) ||
		op.Phase == "prepare" && errors.Is(op.Err, tarp.ErrTooLarge)
}

// Candidate promotion can remove copied Source rows from a finalized stream.
// A workspace refusal, an individual entry and other late errors need their
// own handling. A combined error means cleanup did not prove a clean retry.
func classifyStagedSourceCopyLimit(err error, copiesSurvivors bool) error {
	if !copiesSurvivors || !canReplaceStagedLimit(err) {
		return err
	}
	op := err.(*tarp.OpError)
	limit, ok := op.Err.(*tarp.BatchLimitError)
	if op.Phase != "input" || !ok || limit.Actual <= limit.Limit {
		return err
	}
	if limit.Kind == tarp.BatchInputCountLimit && limit.Limit == tarp.MaxStagedApplyEntries ||
		limit.Kind == tarp.BatchRecordBytesLimit && limit.Limit == tarp.MaxStagedApplyBytes {
		return errors.Join(ErrSourceRetirementStagedLimit, err)
	}
	return err
}

// Ordinary requests write directly into Tarp's owned batch arena. Only
// oversized requests need a sorted plan for staged publication.
type boundedUpdate struct {
	sourceRetirementPreparation
	db           *DB
	generation   uint64
	batch        tarp.WriteBatch
	sizer        tarp.WriteBatchSizer
	topology     topology.Changes
	deadlines    [len(tombstoneDeadlineIndexes)]boundedDeadlineUpdate
	sourceCensus map[string]rowrun.Edit
	edgeCensus   EdgeFloorCensus
	ctx          context.Context
	snapshot     *tarp.Snapshot
	graphBytes   uint64
	charge       *rowRunCharge
	oversized    bool
	err          error
}

type boundedDeadlineUpdate struct {
	edits    map[string]rowrun.Edit // final primary floor edits
	checked  bool
	revision uint64
}

func (b *boundedUpdate) Put(k, v []byte) {
	if b.err == nil {
		b.err = rejectDirectOwnedRowEdit(k)
	}
	b.put(k, v)
}

func (b *boundedUpdate) put(k, v []byte) {
	if b.fits(k, v) {
		b.batch.Put(k, v)
		b.topology.Note(k, true)
		b.noteTombstoneDeadline(k, v, false)
		b.noteSourceCensus(k, v, false)
	}
}

func (b *boundedUpdate) Delete(k []byte) {
	if b.err == nil {
		b.err = rejectDirectOwnedRowEdit(k)
	}
	if b.fits(k, nil) {
		b.batch.Delete(k)
		b.topology.Note(k, false)
		b.noteTombstoneDeadline(k, nil, true)
		b.noteSourceCensus(k, nil, true)
	}
}

func deadlineIndexForPrimary(family byte) (int, bool) {
	switch FloorKind(family) {
	case VertexTombstone:
		return vertexDeadlineIndex, true
	case ContributionTombstone:
		return contributionDeadlineIndex, true
	case EdgeTombstone:
		return edgeDeadlineIndex, true
	default:
		return 0, false
	}
}

func floorRevisionIndex(family byte) (int, bool) {
	if FloorKind(family) == EdgeBarrier {
		return edgeDeadlineIndex, true
	}
	return deadlineIndexForPrimary(family)
}

func (b *boundedUpdate) noteTombstoneDeadline(k, v []byte, remove bool) {
	if k[0] != rowcodec.GraphDomain {
		return
	}
	id, present := floorRevisionIndex(k[9])
	if !present {
		return
	}
	index, update := tombstoneDeadlineIndexes[id], &b.deadlines[id]
	if !update.checked {
		update.checked = true
		update.revision, b.err = index.revision(b.ctx, b.snapshot, b.generation)
		if b.err == nil && id == edgeDeadlineIndex && update.revision != 0 {
			b.edgeCensus, b.err = readEdgeFloorCensus(b.ctx, b.snapshot, b.generation, update.revision)
		}
	}
	if update.revision == 0 {
		return
	}
	if update.edits == nil {
		update.edits = make(map[string]rowrun.Edit)
	}
	update.edits[string(k)] = rowrun.Edit{Value: bytes.Clone(v), Deleted: remove}
}

func (b *boundedUpdate) finishTombstoneDeadlines(ctx context.Context, snap *tarp.Snapshot) error {
	for id, index := range tombstoneDeadlineIndexes {
		update := &b.deadlines[id]
		var changed bool
		var edgeDelta edgeFloorDelta
		for _, key := range slices.Sorted(maps.Keys(update.edits)) {
			edit := update.edits[key]
			different, delta, err := index.stage(ctx, snap, b.generation, b, []byte(key), edit.Value, edit.Deleted)
			if err != nil {
				return err
			}
			if id == edgeDeadlineIndex {
				edgeDelta.note(key[9], delta)
			}
			changed = changed || different
			if b.oversized || b.err != nil {
				return b.err
			}
		}
		if changed {
			if err := index.stageNextRevision(b, b.generation, update.revision); err != nil {
				return err
			}
			if id == edgeDeadlineIndex && !b.oversized && b.err == nil {
				census, err := stageEdgeFloorCensus(b, b.generation, update.revision, b.edgeCensus, edgeDelta)
				if err != nil {
					return err
				}
				b.edgeCensus = census
			}
			update.revision++
			if b.oversized || b.err != nil {
				return b.err
			}
		}
	}
	return b.err
}

func (b *boundedUpdate) fits(k, v []byte) bool {
	if b.err != nil || b.oversized && b.charge == nil {
		return false
	}
	cost, err := rowSize(b.generation, k, v)
	if err != nil {
		b.err = err
		return false
	}
	if b.charge != nil {
		b.charge.note(k, v)
	}
	if b.oversized {
		return false
	}
	if err := b.sizer.Add(uint64(len(k)), uint64(len(v))); err != nil {
		if canCoalesce(err) {
			b.oversized = true
		} else {
			b.err = err
		}
		return false
	}
	if k[0] == 'G' {
		b.graphBytes += cost
	}
	return true
}

func rowSize(gen uint64, k, v []byte) (uint64, error) {
	if len(k) < 10 || (k[0] != 'G' && k[0] != 'S') || binary.BigEndian.Uint64(k[1:9]) != gen {
		return 0, errors.New("graphstore: update outside the active generation")
	}
	cost := uint64(len(k)) + uint64(len(v)) + 48
	if cost > uint64(maxRecordBytes) {
		return 0, tarp.ErrTooLarge
	}
	return cost, nil
}

type rowUpdate struct {
	check RowCommitCheck
	sourceRetirementPreparation
	db                *DB
	snapshot          *tarp.Snapshot
	sorter            *rowrun.Sorter
	workspace         *rowrun.Workspace
	byteLease         *rowrun.ByteLease
	generation        uint64
	deadlineRevisions [len(tombstoneDeadlineIndexes)]uint64
	edgeCensus        EdgeFloorCensus
	err               error
}

func newRowUpdate(ctx context.Context, generation uint64, directory string, workspace *rowrun.Workspace) rowUpdate {
	return rowUpdate{
		generation: generation, sorter: rowrun.New(ctx, directory, maxRecordBytes, workspace), workspace: workspace,
	}
}

func (p *rowUpdate) useByteLease(lease *rowrun.ByteLease) {
	p.byteLease = lease
	p.sorter.UseByteLease(lease)
}

func (p *rowUpdate) finishTombstoneDeadlines(ctx context.Context, snap *tarp.Snapshot, dir string) (result error) {
	var ready bool
	for id, index := range tombstoneDeadlineIndexes {
		revision, err := index.revision(ctx, snap, p.generation)
		if err != nil {
			return err
		}
		p.deadlineRevisions[id] = revision
		if id == edgeDeadlineIndex && revision != 0 {
			p.edgeCensus, err = readEdgeFloorCensus(ctx, snap, p.generation, revision)
			if err != nil {
				return err
			}
		}
		ready = ready || revision != 0
	}
	if !ready {
		return nil
	}
	deltas := newRowUpdate(ctx, p.generation, dir, p.workspace)
	deltas.useByteLease(p.byteLease)
	defer func() { result = errors.Join(result, deltas.sorter.Close()) }()
	graphPrefix := string(deadlineRowPrefix(p.generation, 0)[:9])
	var changed [len(tombstoneDeadlineIndexes)]bool
	var edgeDelta edgeFloorDelta
	for row, err := range p.sorter.Rows() {
		if err != nil {
			return err
		}
		if row.Key < graphPrefix {
			continue
		}
		if !strings.HasPrefix(row.Key, graphPrefix) || row.Key[9] > byte(ContributionTombstone) {
			break
		}
		id, present := floorRevisionIndex(row.Key[9])
		if !present || p.deadlineRevisions[id] == 0 {
			continue
		}
		different, delta, err := tombstoneDeadlineIndexes[id].stage(ctx, snap, p.generation, &deltas, []byte(row.Key), row.Value, row.Deleted)
		if err != nil {
			return err
		}
		if id == edgeDeadlineIndex {
			edgeDelta.note(row.Key[9], delta)
		}
		changed[id] = changed[id] || different
		if deltas.err != nil {
			return deltas.err
		}
	}
	for id, index := range tombstoneDeadlineIndexes {
		if changed[id] {
			if err := index.stageNextRevision(&deltas, p.generation, p.deadlineRevisions[id]); err != nil {
				return err
			}
			if id == edgeDeadlineIndex && deltas.err == nil {
				census, err := stageEdgeFloorCensus(&deltas, p.generation, p.deadlineRevisions[id], p.edgeCensus, edgeDelta)
				if err != nil {
					return err
				}
				p.edgeCensus = census
			}
			p.deadlineRevisions[id]++
			if deltas.err != nil {
				return deltas.err
			}
		}
	}
	if err := deltas.sorter.Seal(); err != nil {
		return err
	}
	for row, err := range deltas.sorter.Rows() {
		if err != nil {
			return err
		}
		p.set([]byte(row.Key), row.Value, row.Deleted)
		if p.err != nil {
			return p.err
		}
	}
	return ctx.Err()
}

func (p *rowUpdate) Put(key, value []byte) { p.set(key, value, false) }
func (p *rowUpdate) Delete(key []byte)     { p.set(key, nil, true) }

func (p *rowUpdate) set(key, value []byte, remove bool) {
	if p.err == nil {
		p.err = rejectDirectOwnedRowEdit(key)
	}
	p.setOwned(key, value, remove)
}

func (p *rowUpdate) setOwned(key, value []byte, remove bool) {
	if p.err != nil {
		return
	}
	if _, err := rowSize(p.generation, key, value); err != nil {
		p.err = err
		return
	}
	p.err = p.sorter.Set(key, value, remove)
}

func rowExists(ctx context.Context, snap *tarp.Snapshot, key string) (bool, error) {
	for _, err := range snap.KeysRange(ctx, []byte(key), append([]byte(key), 0)) {
		return err == nil, err
	}
	return false, ctx.Err()
}

func (p *rowUpdate) effectiveRows(ctx context.Context, snap *tarp.Snapshot) iter.Seq2[rowrun.Edit, error] {
	return func(yield func(rowrun.Edit, error) bool) {
		for row, err := range p.sorter.Rows() {
			if err == nil && row.Deleted {
				var present bool
				present, err = rowExists(ctx, snap, row.Key)
				if err == nil && !present {
					continue
				}
			}
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}

// The caller holds the writer gate. Only the last commit changes the logical
// revision. Interrupted copies remain unreachable and are reclaimed on reopen.
func (db *DB) replaceRows(ctx context.Context, snap *tarp.Snapshot, p *rowUpdate, next manifest) error {
	if db.sourceCandidate != nil {
		return ErrSourceRetirementPending
	}
	var uncertified [len(tombstoneDeadlineIndexes)]tombstoneDeadlineIndex
	for id, index := range tombstoneDeadlineIndexes {
		ready, err := index.ready(ctx, snap, p.generation)
		if err != nil {
			return err
		}
		if !ready {
			uncertified[id] = index
		}
	}
	var filter retiredSourceFilter
	if db.head.sourceRetirement == p.generation {
		ledger, err := readSourceRetirementLedger(ctx, snap, db.head)
		if err != nil {
			return err
		}
		filter.ledger = ledger
	}
	retired := func(key []byte) (bool, error) {
		if filter.ledger.generation == 0 || len(key) < 10 || key[0] != rowcodec.GraphDomain {
			return false, nil
		}
		switch key[9] {
		case rowcodec.SourceRetirementFamily:
			return true, nil
		case rowcodec.SourceFamily, rowcodec.SourceOrderFamily:
			return filter.matchesSource(ctx, snap, key[9], key)
		default:
			return false, nil
		}
	}
	allocation := db.head
	if allocation.allocated == math.MaxUint64 {
		return errors.New("graphstore: exhausted generation IDs")
	}
	db.interruptKeyOrder()
	allocation.allocated++
	id := allocation.allocated
	var marker tarp.WriteBatch
	marker.Put(generationMarker(id), nil)
	if err := db.commit(allocation, &marker); err != nil {
		return err
	}
	defer db.requestReclamation()
	// replaceRows already holds the writer gate. Use the same chunk owner as
	// Snapshot staging without reacquiring the gate or retaining a large-row arena.
	chunk := newGenerationBatch(ctx, id, 512, 1<<20, func(writer *generationWriter) error {
		return db.apply(&writer.batch)
	})
	write := func(oldKey, value []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Active startup can recover an interrupted build. A replacement
		// generation copies only certified projection rows.
		for _, index := range uncertified {
			if index.family != 0 && len(oldKey) >= 10 && (oldKey[0] == rowcodec.GraphDomain && oldKey[9] == index.family ||
				oldKey[0] == 'S' && len(oldKey) == 10 &&
					(oldKey[9] == index.revisionFamily || index.kind == EdgeTombstone && oldKey[9] == edgeFloorCensusFamily)) {
				return nil
			}
		}
		key := bytes.Clone(oldKey)
		binary.BigEndian.PutUint64(key[1:9], id)
		if isRetiredD4Family(key) {
			chunk.putRetiredD4(key, value)
		} else {
			chunk.Put(key, value)
		}
		return chunk.Err()
	}
	readEdit, stop := iter.Pull2(p.sorter.Rows())
	defer stop()
	change, changeErr, more := readEdit()
	writeEditsBefore := func(key string) error {
		for more {
			if changeErr != nil {
				return changeErr
			}
			if key != "" && change.Key >= key {
				break
			}
			masked, err := retired([]byte(change.Key))
			if err != nil {
				return err
			}
			if masked {
				return fmt.Errorf("%w: row replacement edits retired Source debt", ErrInvalidRow)
			}
			if !change.Deleted {
				if err := write([]byte(change.Key), change.Value); err != nil {
					return err
				}
			}
			change, changeErr, more = readEdit()
		}
		return nil
	}
	for _, domain := range []byte{'G', 'S'} {
		prefix := binary.BigEndian.AppendUint64([]byte{domain}, p.generation)
		rows := snap.ScanPrefix(ctx, prefix)
		if domain == rowcodec.GraphDomain && filter.ledger.generation != 0 {
			rows = scanOutsideSourceRetirement(ctx, snap, filter.ledger, prefixBounds(prefix), func(span scanBounds) iter.Seq2[tarp.Entry, error] {
				return snap.ScanRange(ctx, span.lower, span.upper)
			})
		}
		for entry, err := range rows {
			if err != nil {
				return err
			}
			key := string(entry.Key)
			if err := writeEditsBefore(key); err != nil {
				return err
			}
			masked, err := retired(entry.Key)
			if err != nil {
				return err
			}
			if (!more || change.Key != key) && !masked {
				if err := write(entry.Key, entry.Value); err != nil {
					return err
				}
			}
		}
	}
	if err := writeEditsBefore(""); err != nil {
		return err
	}
	if err := chunk.Flush(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	next.active, next.allocated = id, id
	return db.commit(next, &tarp.WriteBatch{})
}
