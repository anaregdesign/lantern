package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math"
	"sort"
	"sync"

	"github.com/anaregdesign/lantern/core/hlc"
)

// originStateTracker records the contiguous committed (last_seq, last_hlc)
// prefix for each origin NodeID. It backs PeerStatus and Snapshot cutoffs.
//
// Update sites:
//
//   - ApplyMutation calls Record after graph apply and relay-log append.
//   - local publication calls Record after the local log append.
//   - verified Snapshot publication advances origin cutoffs. This is the only
//     way to skip a missing log prefix.
//
// Concurrency: a single RWMutex protects the map. Updates are O(1);
// the snapshot returned by States() is a copy so callers can iterate
// without holding the lock.
type originStateTracker struct {
	mu sync.RWMutex
	m  map[hlc.NodeID]originRow
}

type originRow struct {
	seq uint64
	hlc hlc.Timestamp
}

type originProjectionStage struct {
	tracker  *originStateTracker
	previous []originProjectionUndo
}

type graphOriginProjectionStage struct {
	tracker  *originStateTracker
	union    tarpGraphOriginUnion
	stamp    hlc.Timestamp
	reserved snapshotOriginSelection
}

type originProjectionUndo struct {
	origin   hlc.NodeID
	previous originRow
}

func newOriginStateTracker() *originStateTracker {
	return &originStateTracker{m: make(map[hlc.NodeID]originRow)}
}

var errOriginStateRegresses = errors.New("service: receipt baseline origin vector does not dominate local state")

func validateBaselineOriginState(states []OriginState) error {
	var previous hlc.NodeID
	for i, state := range states {
		if state.Origin == (hlc.NodeID{}) || state.LastSeq == 0 ||
			state.LastHLC.WallNs <= 0 || state.LastHLC.NodeID != state.Origin ||
			(i != 0 && bytes.Compare(previous[:], state.Origin[:]) >= 0) {
			return errors.New("service: invalid receipt baseline origin state")
		}
		previous = state.Origin
	}
	return nil
}

func baselineOriginDominates(candidate OriginState, existing originRow) bool {
	if candidate.LastSeq == existing.seq {
		return candidate.LastHLC.Equal(existing.hlc)
	}
	return candidate.LastSeq > existing.seq && !candidate.LastHLC.Less(existing.hlc)
}

// The native origin table and candidate vector are both in raw NodeID order.
func validateOriginStateDominance(source []OriginState, visit func(func(OriginState) error) error) error {
	if err := validateBaselineOriginState(source); err != nil {
		return err
	}
	return visit(func(existing OriginState) error {
		for len(source) > 0 && bytes.Compare(source[0].Origin[:], existing.Origin[:]) < 0 {
			source = source[1:]
		}
		if len(source) == 0 || source[0].Origin != existing.Origin ||
			!baselineOriginDominates(source[0], originRow{seq: existing.LastSeq, hlc: existing.LastHLC}) {
			return errOriginStateRegresses
		}
		return nil
	})
}

// Stage the recovery projection from an already certified whole image.
// Keep only the old rows needed to restore it if selection is refused.
func (t *originStateTracker) stageReceiptOriginProjection(states []OriginState) *originProjectionStage {
	stage := t.beginOriginProjection()
	for _, row := range states {
		stage.set(row.Origin, originRow{seq: row.LastSeq, hlc: row.LastHLC})
	}
	if len(t.m) != len(states) {
		for origin := range t.m {
			index := sort.Search(len(states), func(i int) bool {
				return bytes.Compare(states[i].Origin[:], origin[:]) >= 0
			})
			if index == len(states) || states[index].Origin != origin {
				stage.set(origin, originRow{})
			}
		}
	}
	return stage
}

// Reserve missing map cells before the WAL while the recovery projection is
// private. Keep existing values in place until the ring releases the cut.
func (t *originStateTracker) stageGraphOriginProjection(union tarpGraphOriginUnion, stamp hlc.Timestamp) *graphOriginProjectionStage {
	t.mu.Lock()
	stage := &graphOriginProjectionStage{tracker: t, union: union, stamp: stamp}
	ready := false
	defer func() {
		if !ready {
			stage.Abort()
		}
	}()
	for index := range union.advances.indices() {
		origin := union.cutoffs[index].origin
		if _, exists := t.m[origin]; !exists {
			stage.reserved.mark(index, len(union.cutoffs))
			t.m[origin] = originRow{}
		}
	}
	ready = true
	return stage
}

func (s *graphOriginProjectionStage) Commit() {
	if s.tracker == nil {
		return
	}
	for index := range s.union.advances.indices() {
		cutoff := s.union.cutoffs[index]
		s.tracker.m[cutoff.origin] = originRow{seq: cutoff.seq, hlc: s.stamp}
	}
	s.tracker.mu.Unlock()
	s.tracker = nil
}

func (s *graphOriginProjectionStage) Abort() {
	if s.tracker == nil {
		return
	}
	for index := range s.reserved.indices() {
		delete(s.tracker.m, s.union.cutoffs[index].origin)
	}
	s.tracker.mu.Unlock()
	s.tracker = nil
}

func (t *originStateTracker) beginOriginProjection() *originProjectionStage {
	t.mu.Lock()
	return &originProjectionStage{tracker: t}
}

func (s *originProjectionStage) set(id hlc.NodeID, next originRow) {
	previous := s.tracker.m[id]
	if previous == next {
		return
	}
	s.previous = append(s.previous, originProjectionUndo{origin: id, previous: previous})
	s.put(id, next)
}

func (s *originProjectionStage) put(id hlc.NodeID, row originRow) {
	if row.seq == 0 {
		delete(s.tracker.m, id)
	} else {
		s.tracker.m[id] = row
	}
}

func (s *originProjectionStage) Commit() {
	if s.tracker != nil {
		s.tracker.mu.Unlock()
		s.tracker = nil
	}
}

func (s *originProjectionStage) Abort() {
	if s.tracker == nil {
		return
	}
	for _, edit := range s.previous {
		s.put(edit.origin, edit.previous)
	}
	s.Commit()
}

// Record advances only to the next contiguous seq. It returns false for
// duplicates and gaps, preventing a high observed seq from hiding an
// unpublished prefix. The caller must hold the executor commit gate across
// graph/log work; this tracker lock only protects map access.
//
// A zero origin (all-zero NodeID) is silently dropped and returns
// false: the wire protocol forbids zero NodeIDs and accepting them
// would conflate "unset" with "node-zero" in the PeerStatus map.
func (t *originStateTracker) Record(origin hlc.NodeID, seq uint64, ts hlc.Timestamp) bool {
	var zero hlc.NodeID
	if origin == zero {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, ok := t.m[origin]
	if !nextContiguousOriginSeq(seq, prev, ok) {
		return false
	}
	t.m[origin] = originRow{seq: seq, hlc: ts}
	return true
}

// recordProven updates the recovery projection after the native WAL proved
// and released this row. The projection supplies no admission authority.
func (t *originStateTracker) recordProven(origin hlc.NodeID, seq uint64, ts hlc.Timestamp) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.m[origin] = originRow{seq: seq, hlc: ts}
}

func nextContiguousOriginSeq(seq uint64, prev originRow, exists bool) bool {
	return seq != 0 && ((!exists && seq == 1) || (exists && seq == prev.seq+1))
}

// originRowStage is a one-row, single-owner pre-WAL stage. It retains the
// tracker write lock from stageNext through Commit or Abort, keeping States,
// LocalSeq, and concurrent updates from observing the tentative row. The
// caller must also hold its executor-wide publication gate for graph/log and
// Snapshot readers; this tracker lock alone is not a cross-component commit.
// A stage must be finished exactly once on the owning goroutine. Abort may be
// deferred as a panic guard because it is a no-op after Commit.
type originRowStage struct {
	tracker  *originStateTracker
	origin   hlc.NodeID
	previous originRow
	existed  bool
	finished bool
}

// stageNext tentatively installs only the next contiguous local or remote
// origin row. All map growth and validation occur before the caller's WAL
// write. A rejected zero origin, duplicate, gap, or zero seq leaves the
// tracker unlocked and unchanged. Snapshot jumps remain AdvanceSnapshot's
// responsibility and cannot be staged here.
func (t *originStateTracker) stageNext(origin hlc.NodeID, seq uint64, ts hlc.Timestamp) (*originRowStage, bool) {
	return t.stage(origin, seq, ts, true)
}

func (t *originStateTracker) stage(origin hlc.NodeID, seq uint64, ts hlc.Timestamp, validatePrevious bool) (*originRowStage, bool) {
	var zero hlc.NodeID
	if origin == zero {
		return nil, false
	}
	t.mu.Lock()
	release := true
	defer func() {
		if release {
			t.mu.Unlock()
		}
	}()
	prev, exists := t.m[origin]
	if validatePrevious && !nextContiguousOriginSeq(seq, prev, exists) {
		return nil, false
	}
	stage := &originRowStage{tracker: t, origin: origin, previous: prev, existed: exists}
	t.m[origin] = originRow{seq: seq, hlc: ts}
	release = false
	return stage, true
}

// Commit makes the already installed row visible by releasing the tracker
// lock. It performs no map mutation or allocation after a successful WAL
// write. The caller's executor-wide publication gate must remain held until
// its graph, receipt, and log state are also fully published.
func (s *originRowStage) Commit() {
	if s == nil || s.finished {
		return
	}
	s.finished = true
	s.tracker.mu.Unlock()
}

// Abort restores the exact previous row or absence before releasing the
// tracker lock. It is idempotent so callers can defer it across WAL panics.
func (s *originRowStage) Abort() {
	if s == nil || s.finished {
		return
	}
	if s.existed {
		s.tracker.m[s.origin] = s.previous
	} else {
		delete(s.tracker.m, s.origin)
	}
	s.finished = true
	s.tracker.mu.Unlock()
}

// AdvanceSnapshot accepts a verified snapshot's per-origin cutoff. Snapshot
// replay has already materialized every effect through this seq, so this is
// the one intentional jump over log entries absent from this replica.
func (t *originStateTracker) AdvanceSnapshot(origin hlc.NodeID, seq uint64, ts hlc.Timestamp) bool {
	var zero hlc.NodeID
	if origin == zero || seq == 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if seq <= t.m[origin].seq {
		return false
	}
	t.m[origin] = originRow{seq: seq, hlc: ts}
	return true
}

// OriginState is a snapshot row returned by States().
type OriginState struct {
	Origin  hlc.NodeID
	LastSeq uint64
	LastHLC hlc.Timestamp
}

// States returns a copy of every recorded origin in deterministic
// (Origin-bytes ascending) order. Safe to call concurrently with
// Record.
func (t *originStateTracker) States() []OriginState {
	t.mu.RLock()
	rows := copyOriginStates(t.m)
	t.mu.RUnlock()
	sortOriginStates(rows)
	return rows
}

// appendResumeCursor visits the recovery projection under its read lock.
// Only the final cursor is retained, and the first exhausted Origin is
// selected in the same byte order as the standalone state export.
func (t *originStateTracker) appendResumeCursor(ctx context.Context, cursor map[string]uint64) error {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	var first hlc.NodeID
	var exhausted bool
	for id, row := range t.m {
		if err := ctx.Err(); err != nil {
			return err
		}
		if row.seq == math.MaxUint64 {
			if !exhausted || bytes.Compare(id[:], first[:]) < 0 {
				first, exhausted = id, true
			}
			continue
		}
		if !exhausted {
			cursor[hex.EncodeToString(id[:])] = row.seq + 1
		}
	}
	if exhausted {
		return exhaustedOriginResumeCursor(first)
	}
	return nil
}

func copyOriginStates(rows map[hlc.NodeID]originRow) []OriginState {
	out := make([]OriginState, 0, len(rows))
	for id, row := range rows {
		out = append(out, OriginState{Origin: id, LastSeq: row.seq, LastHLC: row.hlc})
	}
	return out
}

func sortOriginStates(out []OriginState) {
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Origin, out[j].Origin
		for k := range a {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return false
	})
}

// LocalSeq returns the contiguous committed cutoff for origin, or 0 when
// the origin has never been seen. Safe to call concurrently with Record.
func (t *originStateTracker) LocalSeq(origin hlc.NodeID) uint64 {
	row, _ := t.rowAndCount(origin)
	return row.seq
}

func (t *originStateTracker) rowAndCount(origin hlc.NodeID) (originRow, int) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.m[origin], len(t.m)
}

// OriginCount returns the number of distinct origin NodeIDs currently
// recorded. Used by provider/metrics to sample
// lantern_origin_states_count. Safe to call concurrently with Record.
func (t *originStateTracker) OriginCount() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.m)
}

// OriginStatesCount returns the number of distinct origins currently
// recorded in the per-origin watermark table, or 0 when the tracker is
// unwired. Used by provider/metrics to sample lantern_origin_states_count.
func (s *Executor) OriginStatesCount() int {
	if s.runtime != nil && s.runtime.tarp != nil {
		witness := s.runtime.tarp.acknowledgedOrigins.Load()
		if witness != nil {
			return int(min(witness.count, uint64(math.MaxInt)))
		}
	}
	if s.origins == nil {
		return 0
	}
	return s.origins.OriginCount()
}

// Graph-first owners already hold the exclusive publication cut. They
// release the accepted Origin just after the ring and other callbacks.
func (s *Executor) releaseGraphFirstOrigin(origin hlc.NodeID, seq uint64, ts hlc.Timestamp, prepared *tarpOriginWALAttempt) bool {
	if prepared != nil {
		if !prepared.prior.relay.requiresOriginRecovery() {
			s.origins.recordProven(origin, seq, ts)
		}
		prepared.publish()
		return true
	}
	return s.origins.Record(origin, seq, ts)
}
