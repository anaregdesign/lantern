package mutationreceipt

import (
	"bytes"
	"errors"
	"math"
	"sort"
	"time"
)

const snapshotVersion = 1

var (
	ErrInvalidSnapshot         = errors.New("mutationreceipt: invalid receipt snapshot")
	ErrRetiredEpochSnapshot    = errors.New("mutationreceipt: retired-epoch receipt snapshot is not supported")
	ErrSnapshotDoesNotDominate = errors.New("mutationreceipt: snapshot omits or changes a retained receipt")
)

// Snapshot is a detached copy of one Store's known receipts and clock
// high-water. It is only one component of a future graph/receipt/origin
// Snapshot cut: exporting or restoring it alone cannot certify an endpoint
// generation, replay a WAL frontier, or authorize receipt-enabled writes.
type Snapshot struct {
	Version              uint32
	Epoch                Epoch
	PolicyFingerprint    [32]byte
	ClockHighWaterMillis int64
	Receipts             []Receipt
}

// SnapshotInstall is a reversible whole-Store replacement. It holds Store.mu
// from BeginSnapshotInstall until Commit or Abort, so direct readers cannot
// observe the staged map/index set. A staged snapshot retains every receiver
// receipt that remains live at the effective clock high-water. The caller must
// commit an enclosing durable boundary containing that high-water before
// Commit.
type SnapshotInstall struct {
	store    *Store
	previous storeSnapshotState
	closed   bool
}

type storeSnapshotState struct {
	receipts      map[ID]Receipt
	groups        map[GroupID]*groupReceiptRows
	contributions map[ContribID]ID
	deadlines     deadlineIndex
	bytes         uint64
	highWaterMS   int64
}

// Snapshot returns receipt rows sorted by operation ID so equivalent Store
// states have a deterministic representation. Result bytes are copied; the
// caller may retain or mutate the returned value after this call. Store
// snapshots intentionally remain active-epoch-only; a known old-epoch receipt
// fails the whole export instead of creating an incomplete backup.
func (s *Store) Snapshot() (Snapshot, error) {
	if s.externalAdmission {
		return Snapshot{}, ErrTransactionState
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.highWaterFault != nil {
		return Snapshot{}, s.highWaterFault
	}
	state := Snapshot{
		Version:              snapshotVersion,
		Epoch:                s.epoch,
		PolicyFingerprint:    s.fingerprint,
		ClockHighWaterMillis: s.highWaterMS,
		Receipts:             make([]Receipt, 0, len(s.receipts)),
	}
	for _, receipt := range s.receipts {
		if err := s.validateSnapshotEpoch(receipt.ID); err != nil {
			return Snapshot{}, err
		}
		state.Receipts = append(state.Receipts, cloneReceipt(receipt))
	}
	sort.Slice(state.Receipts, func(i, j int) bool {
		return bytes.Compare(state.Receipts[i].ID[:], state.Receipts[j].ID[:]) < 0
	})
	return state, nil
}

// MatchesSnapshot reports whether Snapshot would return exactly state and
// returns the current clock high-water from that same Store cut, including
// on a mismatch. Like Snapshot, it waits for staged changes and checks for
// persisted clock faults and unsupported epochs. It neither advances the
// clock nor copies the Store or the caller's snapshot.
func (s *Store) MatchesSnapshot(state Snapshot) (matches bool, highWaterMillis int64, err error) {
	if s.externalAdmission {
		return false, 0, ErrTransactionState
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.highWaterFault != nil {
		return false, 0, s.highWaterFault
	}
	for _, receipt := range s.receipts {
		if err := s.validateSnapshotEpoch(receipt.ID); err != nil {
			return false, 0, err
		}
	}
	highWaterMillis = s.highWaterMS
	if state.Version != snapshotVersion || state.Epoch != s.epoch || state.PolicyFingerprint != s.fingerprint ||
		state.ClockHighWaterMillis != highWaterMillis || state.Receipts == nil || len(state.Receipts) != len(s.receipts) {
		return false, highWaterMillis, nil
	}
	for i, expected := range state.Receipts {
		if i != 0 && bytes.Compare(state.Receipts[i-1].ID[:], expected.ID[:]) >= 0 {
			return false, highWaterMillis, nil
		}
		actual, found := s.receipts[expected.ID]
		if !found || actual.Intent != expected.Intent || actual.DeadlineMillis != expected.DeadlineMillis ||
			actual.LifecycleReduction != expected.LifecycleReduction || !bytes.Equal(actual.Result, expected.Result) ||
			len(expected.Result) == 0 && expected.Result != nil {
			return false, highWaterMillis, nil
		}
	}
	return true, highWaterMillis, nil
}

func (s *Store) validateSnapshotEpoch(id ID) error {
	epoch, _, err := id.parts()
	if err != nil {
		return ErrInvalidSnapshot
	}
	if epoch != s.epoch {
		return ErrRetiredEpochSnapshot
	}
	return nil
}

// NewFromSnapshotWithClockHighWaterSink validates the complete detached
// snapshot before advancing the durable high-water and returning a Store.
// The caller still must certify the matching graph, WAL, origin, and epoch
// cut before publishing it for serving.
func NewFromSnapshotWithClockHighWaterSink(config Config, state Snapshot, sink ClockHighWaterSink) (*Store, error) {
	s, err := NewFromSnapshot(config, state)
	if err != nil {
		return nil, err
	}
	if err := s.attachClockHighWaterSink(sink); err != nil {
		return nil, err
	}
	return s, nil
}

// NewExternalAdmissionStore starts the clock of a previously certified durable
// ledger. The caller supplies the recovered clock floor and committed read
// cuts for admission, status and capture. Store stages transaction-local
// evidence and keeps no resident receipt rows or indexes in this mode.
func NewExternalAdmissionStore(config Config, sink ClockHighWaterSink) (*Store, error) {
	s, err := newStore(config, true)
	if err != nil {
		return nil, err
	}
	if err := s.attachClockHighWaterSink(sink); err != nil {
		return nil, err
	}
	return s, nil
}

// ValidateSnapshot checks the same complete active-epoch snapshot contract as
// NewFromSnapshot without importing receipts or retaining their result bytes.
func ValidateSnapshot(config Config, state Snapshot) error {
	_, err := inspectSnapshot(config, state, false)
	return err
}

// ValidateCanonicalSnapshot checks exact opaque results at the supplied
// policy's original clock, without advancing or normalizing the snapshot.
// Empty outer receipt slices may be nil or non-nil.
func ValidateCanonicalSnapshot(config Config, state Snapshot) error {
	if err := ValidateSnapshot(config, state); err != nil {
		return err
	}
	var configuredHighWater int64
	if !config.ClockHighWater.IsZero() {
		configuredHighWater = config.ClockHighWater.UnixMilli()
	}
	if configuredHighWater != state.ClockHighWaterMillis || !hasCanonicalSnapshotResults(state) {
		return ErrInvalidSnapshot
	}
	return nil
}

// cloneReceipt preserves every scalar and normalizes only zero-length
// result slices. Snapshot validation already certified ordering and expiry.
func hasCanonicalSnapshotResults(state Snapshot) bool {
	for _, row := range state.Receipts {
		if row.Result != nil && len(row.Result) == 0 {
			return false
		}
	}
	return true
}

// NewFromSnapshot validates and rebuilds the bounded indexes for a complete
// Store snapshot of the same active epoch and policy. A higher caller-supplied
// ClockHighWater expires old rows without reopening their IDs. It cannot
// establish that this snapshot includes every committed WAL envelope or the
// matching graph cut; the caller must perform those checks before serving.
func NewFromSnapshot(config Config, state Snapshot) (*Store, error) {
	return inspectSnapshot(config, state, true)
}

func inspectSnapshot(config Config, state Snapshot, restore bool) (*Store, error) {
	if state.Version != snapshotVersion || state.Epoch == (Epoch{}) ||
		state.ClockHighWaterMillis < 0 || config.Epoch != state.Epoch {
		return nil, ErrInvalidSnapshot
	}

	s, err := New(config)
	if err != nil {
		return nil, err
	}
	if state.PolicyFingerprint != s.fingerprint {
		return nil, ErrInvalidSnapshot
	}
	if state.ClockHighWaterMillis > s.highWaterMS {
		s.highWaterMS = state.ClockHighWaterMillis
	}
	if len(state.Receipts) > s.maxEntries {
		return nil, ErrInvalidSnapshot
	}
	if err := validateSnapshotRelationships(state.Receipts); err != nil {
		return nil, err
	}
	snapshotBytes := uint64(0)
	for i, receipt := range state.Receipts {
		if i != 0 && bytes.Compare(state.Receipts[i-1].ID[:], receipt.ID[:]) >= 0 {
			return nil, ErrInvalidSnapshot
		}
		if err := validateSnapshotReceipt(receipt, s.epoch, s.retentionMS, state.ClockHighWaterMillis); err != nil {
			return nil, err
		}
		cost := receipt.cost()
		if cost > s.maxBytes-snapshotBytes {
			return nil, ErrInvalidSnapshot
		}
		snapshotBytes += cost
		// Expiry caused by a newer caller-owned clock is safe to apply during
		// restore. The old ID remains non-executable because the high-water is
		// retained even after its bytes are removed.
		if restore && receipt.DeadlineMillis > s.highWaterMS {
			s.restoreSnapshotReceipt(receipt, cost)
		}
	}
	return s, nil
}

func (s *Store) restoreSnapshotReceipt(receipt Receipt, cost uint64) {
	owned := cloneReceipt(receipt)
	s.receipts[owned.ID] = owned
	if owned.HasContrib {
		s.contributions[owned.ContribID] = owned.ID
	}
	liveGroup := s.groups[owned.Group]
	if liveGroup == nil {
		liveGroup = newGroupReceiptRows(owned.Count, 0)
		s.groups[owned.Group] = liveGroup
	}
	liveGroup.put(owned.Index, owned.ID)
	s.deadlines.insert(deadlineEntry{id: owned.ID, deadlineMS: owned.DeadlineMillis})
	s.bytes += cost
}

type snapshotGroupPosition struct {
	group GroupID
	index uint32
}

// SnapshotRelationship is the identity-only proof of an active or retired
// receipt's group position and optional contribution binding.
type SnapshotRelationship struct {
	Epoch      Epoch
	Group      GroupID
	Index      uint32
	Count      uint32
	ContribID  ContribID
	HasContrib bool
}

func snapshotRelationship(epoch Epoch, receipt Receipt) SnapshotRelationship {
	return SnapshotRelationship{
		Epoch: epoch, Group: receipt.Group, Index: receipt.Index, Count: receipt.Count,
		ContribID: receipt.ContribID, HasContrib: receipt.HasContrib,
	}
}

type snapshotRelationships struct {
	groupCounts   map[GroupID]uint32
	positions     map[snapshotGroupPosition]struct{}
	contributions map[ContribID]struct{}
}

func newSnapshotRelationships() snapshotRelationships {
	return snapshotRelationships{
		groupCounts: make(map[GroupID]uint32), positions: make(map[snapshotGroupPosition]struct{}),
		contributions: make(map[ContribID]struct{}),
	}
}

func (r snapshotRelationships) add(receipt Receipt) error {
	if receipt.Count == 0 || receipt.Index >= receipt.Count {
		return ErrInvalidSnapshot
	}
	if receipt.HasContrib {
		if _, exists := r.contributions[receipt.ContribID]; exists {
			return ErrInvalidSnapshot
		}
		r.contributions[receipt.ContribID] = struct{}{}
	}
	if count, exists := r.groupCounts[receipt.Group]; exists && count != receipt.Count {
		return ErrInvalidSnapshot
	}
	r.groupCounts[receipt.Group] = receipt.Count
	position := snapshotGroupPosition{group: receipt.Group, index: receipt.Index}
	if _, duplicate := r.positions[position]; duplicate {
		return ErrInvalidSnapshot
	}
	r.positions[position] = struct{}{}
	return nil
}

func validateSnapshotRelationships(receipts []Receipt) error {
	relationships := newSnapshotRelationships()
	for _, receipt := range receipts {
		if err := relationships.add(receipt); err != nil {
			return err
		}
	}
	return nil
}

// BeginSnapshotInstall validates a complete same-epoch, same-policy snapshot
// and stages its receipt indexes and nondecreasing clock high-water in place
// while retaining the Store object identity. Every receiver receipt still live
// at the effective high-water must be present byte-for-byte in the candidate;
// otherwise replacing it could turn a known retry into NotYetObserved. It
// deliberately does not invoke the Store's high-water sink: the caller must
// durably record the effective high-water in its enclosing commit before
// calling Commit. Abort restores the exact pre-stage state. The caller must
// hold its outer publication cut and defer Abort immediately.
func (s *Store) BeginSnapshotInstall(state Snapshot) (*SnapshotInstall, error) {
	if s == nil {
		return nil, ErrInvalidSnapshot
	}
	if s.externalAdmission {
		return nil, ErrTransactionState
	}
	config := Config{
		Epoch:          s.epoch,
		Retention:      time.Duration(s.retentionMS) * time.Millisecond,
		MaxEntries:     s.maxEntries,
		MaxBytes:       s.maxBytes,
		ClockHighWater: state.ClockHighWater(),
	}
	candidate, err := NewFromSnapshot(config, state)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	release := true
	defer func() {
		if release {
			s.mu.Unlock()
		}
	}()
	if state.ClockHighWaterMillis < s.highWaterMS {
		config.ClockHighWater = time.UnixMilli(s.highWaterMS)
		candidate, err = NewFromSnapshot(config, state)
		if err != nil {
			return nil, err
		}
	}
	if s.highWaterFault != nil {
		return nil, s.highWaterFault
	}
	if err := validateRetainedReceiptDominance(candidate.receipts, s.receipts, candidate.highWaterMS); err != nil {
		return nil, err
	}
	stage := &SnapshotInstall{
		store: s,
		previous: storeSnapshotState{
			receipts:      s.receipts,
			groups:        s.groups,
			contributions: s.contributions,
			deadlines:     s.deadlines,
			bytes:         s.bytes,
			highWaterMS:   s.highWaterMS,
		},
	}
	s.receipts = candidate.receipts
	s.groups = candidate.groups
	s.contributions = candidate.contributions
	s.deadlines = candidate.deadlines
	s.bytes = candidate.bytes
	s.highWaterMS = candidate.highWaterMS
	release = false
	return stage, nil
}

// BeginExternalClockInstall stages the clock for a certified durable baseline.
// The caller must publish the corresponding generation before Commit.
func (s *Store) BeginExternalClockInstall(highWaterMillis int64) (*SnapshotInstall, error) {
	if s == nil || !s.externalAdmission {
		return nil, ErrTransactionState
	}
	s.mu.Lock()
	if s.highWaterFault != nil {
		err := s.highWaterFault
		s.mu.Unlock()
		return nil, err
	}
	if highWaterMillis < s.highWaterMS {
		s.mu.Unlock()
		return nil, ErrInvalidClock
	}
	stage := &SnapshotInstall{store: s, previous: storeSnapshotState{highWaterMS: s.highWaterMS}}
	s.highWaterMS = highWaterMillis
	return stage, nil
}

// Commit publishes the staged receipt state by releasing Store.mu.
func (s *SnapshotInstall) Commit() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	s.store.mu.Unlock()
}

// Abort restores the exact pre-install receipt maps, indexes, and high-water.
func (s *SnapshotInstall) Abort() {
	if s == nil || s.closed {
		return
	}
	store := s.store
	store.receipts = s.previous.receipts
	store.groups = s.previous.groups
	store.contributions = s.previous.contributions
	store.deadlines = s.previous.deadlines
	store.bytes = s.previous.bytes
	store.highWaterMS = s.previous.highWaterMS
	s.closed = true
	store.mu.Unlock()
}

func validateRetainedReceiptDominance(candidate, current map[ID]Receipt, effectiveHighWater int64) error {
	for id, retained := range current {
		if retained.DeadlineMillis <= effectiveHighWater {
			continue
		}
		replacement, ok := candidate[id]
		if !ok || replacement.Intent != retained.Intent || replacement.LifecycleReduction != retained.LifecycleReduction ||
			replacement.DeadlineMillis != retained.DeadlineMillis ||
			!bytes.Equal(replacement.Result, retained.Result) {
			return ErrSnapshotDoesNotDominate
		}
	}
	return nil
}

// ValidateActiveSnapshotRow checks a live row against a certified policy and
// clock. The caller verifies stream order, relationships and total capacity.
func ValidateActiveSnapshotRow(policy Config, highWaterMillis int64, receipt Receipt) error {
	if receipt.DeadlineMillis <= highWaterMillis {
		return ErrInvalidSnapshot
	}
	return ValidateStoredActiveReceiptRow(policy, highWaterMillis, receipt)
}

// ValidateStoredActiveReceiptRow checks the shape and policy-derived deadline
// of an active ledger row. Physical storage may still hold an expired row.
func ValidateStoredActiveReceiptRow(policy Config, highWaterMillis int64, receipt Receipt) error {
	if receipt.Result != nil && len(receipt.Result) == 0 {
		return ErrInvalidSnapshot
	}
	return validateStoredReceipt(receipt, policy.Epoch, policy.Retention.Milliseconds(), highWaterMillis)
}

func validateSnapshotReceipt(receipt Receipt, expectedEpoch Epoch, retentionMS, snapshotHighWater int64) error {
	if receipt.DeadlineMillis <= snapshotHighWater {
		return ErrInvalidSnapshot
	}
	return validateStoredReceipt(receipt, expectedEpoch, retentionMS, snapshotHighWater)
}

func validateStoredReceipt(receipt Receipt, expectedEpoch Epoch, retentionMS, snapshotHighWater int64) error {
	item := receipt.Intent
	epoch, issued, err := item.ID.parts()
	if err != nil || epoch != expectedEpoch || issued > math.MaxInt64-retentionMS ||
		tooFarFuture(issued, snapshotHighWater) ||
		item.Group == (GroupID{}) || item.Count == 0 || item.Index >= item.Count ||
		item.Kind < PutVertex || item.Kind > CreateEdge || !item.Resource.valid(item.Kind) ||
		(item.Kind == AddEdge) != item.HasContrib ||
		(item.HasContrib && item.ContribID == (ContribID{})) ||
		(!item.HasContrib && item.ContribID != (ContribID{})) ||
		(item.Kind == DeleteEdgeContribution && !validEdgeContributionDeleteResult(receipt.Result)) || (item.Kind == CreateEdge && !validCreateEdgeResult(receipt.Result)) || !validLifecycleReduction(receipt) ||
		receipt.DeadlineMillis != issued+retentionMS {
		return ErrInvalidSnapshot
	}
	return nil
}

// ClockHighWater returns the monotonic clock bound to serialize alongside a
// graph/receipt cut. A caller that loses this value must rotate the epoch.
func (state Snapshot) ClockHighWater() time.Time {
	return time.UnixMilli(state.ClockHighWaterMillis)
}
