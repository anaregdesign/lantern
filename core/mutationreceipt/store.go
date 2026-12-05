package mutationreceipt

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

const (
	minRetention          = time.Hour
	maxRetention          = 30 * 24 * time.Hour
	freshWindowMS         = int64((5 * time.Minute) / time.Millisecond)
	committedPastWindowMS = freshWindowMS + int64(hlc.DefaultMaxSkew/time.Millisecond)
	// Logical byte accounting includes the stored ID, digest, group, index,
	// count, deadline, and original result. An Add reverse-index binding
	// additionally owns a copied ContribID and ID. Entry caps bound Go map/
	// heap overhead separately from this logical byte cap.
	receiptFixedBytes = uint64(idSize + sha256.Size + 16 + 4 + 4 + 8 + 1 + 1)
	bindingBytes      = uint64(24 + idSize)
)

var (
	ErrInvalidConfig        = errors.New("mutationreceipt: invalid policy")
	ErrInvalidClock         = errors.New("mutationreceipt: invalid clock")
	ErrInvalidBatch         = errors.New("mutationreceipt: invalid logical-call batch")
	ErrNoLongerProvable     = errors.New("mutationreceipt: operation no longer provable")
	ErrNotFresh             = errors.New("mutationreceipt: absent operation is not fresh")
	ErrIntentConflict       = errors.New("mutationreceipt: operation ID has a different intent or group")
	ErrPartialEnvelope      = errors.New("mutationreceipt: only part of the logical call is known")
	ErrContributionConflict = errors.New("mutationreceipt: contribution ID is already bound")
	ErrCapacity             = errors.New("mutationreceipt: live receipt capacity exhausted")
	ErrTransactionState     = errors.New("mutationreceipt: invalid transaction state")
	ErrHighWaterPersistence = errors.New("mutationreceipt: clock high-water persistence failed")
	// ErrHighWaterRetryable certifies that the sink did not publish the clock
	// update and remains healthy enough to retry it.
	ErrHighWaterRetryable = errors.New("mutationreceipt: clock high-water persistence can be retried")
)

// ClockHighWaterSink must durably record at least millis before returning
// nil. It runs while Store.mu is held and must not call back into the Store.
// Only an error matching ErrHighWaterRetryable permits another persistence
// attempt. Until it succeeds, receipt decisions and captures remain blocked.
type ClockHighWaterSink func(millis int64) error

// Config is immutable for an epoch. Changing the retention horizon or losing
// ClockHighWater requires the caller to rotate the active epoch before any
// further receipt-capable mutation. There is deliberately no default policy:
// positive caps and a one-hour to 30-day horizon must be configured.
type Config struct {
	Epoch          Epoch
	Retention      time.Duration
	MaxEntries     int
	MaxBytes       uint64
	ClockHighWater time.Time
}

// Kind names the receipt-capable exact mutation family. Prefix Delete is
// deliberately absent. Put's condition flag belongs in canonical intent.
type Kind uint8

const (
	PutVertex Kind = iota + 1
	PutEdge
	AddEdge
	DeleteVertex
	DeleteEdge
	DeleteEdgeContribution
	CreateEdge
)

// Intent names one operation in an ordered logical call. Digest must be
// computed from validated canonical semantic fields, not protobuf bytes.
// AddEdge requires a nonzero ContribID for its reverse binding; no other Kind
// may supply one. DeleteEdgeContribution binds its target ID in Digest instead
// of reserving that Add-only reverse binding.
type Intent struct {
	ID         ID
	Group      GroupID
	Index      uint32
	Count      uint32
	Kind       Kind
	Digest     [sha256.Size]byte
	ContribID  ContribID
	HasContrib bool
	Resource   ResourceIdentity
}

// Receipt retains the original public result, including no-op outcomes.
// Result is opaque, exact encoded response data owned by the caller's wire
// contract. Store methods copy it on entry and exit.
type Receipt struct {
	Intent
	Result             []byte
	DeadlineMillis     int64
	LifecycleReduction bool
}

// LogicalBytes returns the charged receipt size, including provenance and any
// contribution binding. It is independent of the durable row encoding.
func (r Receipt) LogicalBytes() uint64 { return r.cost() }

func (r Receipt) cost() uint64 {
	n := receiptFixedBytes + uint64(len(r.Result)) + r.Resource.cost()
	if r.HasContrib {
		n += bindingBytes
	}
	return n
}

func cloneReceipt(r Receipt) Receipt {
	r.Intent = cloneIntent(r.Intent)
	r.Result = append([]byte(nil), r.Result...)
	return r
}

// Status is a read-only local observation. NotYetObserved never proves that
// the mutation did not execute elsewhere in an asynchronous cluster.
type Status uint8

const (
	Confirmed Status = iota + 1
	NotYetObserved
	NoLongerProvable
)

// Stats reports bounded live state. HighWaterMillis must be persisted and
// replicated by a future commit integration; this package itself is memory
// only and cannot certify restart continuity.
type Stats struct {
	Entries                   int
	Bytes                     uint64
	OldestDeadlineMillis      int64
	HighWaterMillis           int64
	LocalAdmissionRejects     uint64
	ReplicationCapacityStalls uint64
	NoLongerProvableLookups   uint64
}

// Observation is one read-only, request-index-aligned receipt lookup result.
// Receipt is populated exactly when Status is Confirmed.
type Observation struct {
	Status  Status
	Receipt Receipt
}

// Store holds only receipt bookkeeping. It does not make graph mutations,
// log entries, or Snapshot cuts atomic. Stage may allocate before WAL while
// its writes are hidden by the lock; Abort reverses those writes, and Commit
// only unlocks. Do not attach this Store to a serving mutation path until its
// outer server publication and recovery boundary is implemented.
type Store struct {
	externalAdmission        bool
	mu                       sync.Mutex
	epoch                    Epoch
	retentionMS              int64
	maxEntries               int
	maxBytes                 uint64
	fingerprint              [sha256.Size]byte
	highWaterMS              int64
	receipts                 map[ID]Receipt
	groups                   map[GroupID]*groupReceiptRows
	contributions            map[ContribID]ID
	deadlines                deadlineIndex
	bytes                    uint64
	admissionReject          uint64
	replicationCapacityStall uint64
	unknownLookups           uint64
	highWaterSink            ClockHighWaterSink
	highWaterFault           error
	highWaterRetryMS         int64 // nonzero only for a proved retryable failure
}

// groupReceiptRows binds every currently retained item position to one
// logical call. Expired positions may disappear independently, but a live
// GroupID cannot be reused for a different call or item at that position.
// A one-item call stores its only ID inline instead of allocating a map for
// that group. Multi-item calls retain position-indexed rows, even after some
// positions expire. MaxEntries bounds this index's overhead separately from
// the logical byte ledger, like deadlineIndex.
type groupReceiptRows struct {
	count  uint32
	single ID
	items  map[uint32]ID
}

func newGroupReceiptRows(count uint32, capacity int) *groupReceiptRows {
	rows := &groupReceiptRows{count: count}
	if count != 1 {
		rows.items = make(map[uint32]ID, capacity)
	}
	return rows
}

func (rows *groupReceiptRows) get(index uint32) (ID, bool) {
	if rows.count == 1 {
		return rows.single, index == 0 && rows.single != (ID{})
	}
	id, exists := rows.items[index]
	return id, exists
}

func (rows *groupReceiptRows) put(index uint32, id ID) {
	if rows.count == 1 {
		rows.single = id
		return
	}
	rows.items[index] = id
}

func (rows *groupReceiptRows) remove(index uint32) bool {
	if rows.count == 1 {
		rows.single = ID{}
		return true
	}
	delete(rows.items, index)
	return len(rows.items) == 0
}

func New(config Config) (*Store, error) {
	return newStore(config, false)
}

func newStore(config Config, externalAdmission bool) (*Store, error) {
	if config.Epoch == (Epoch{}) || config.MaxEntries <= 0 || config.MaxBytes == 0 ||
		config.Retention < minRetention || config.Retention > maxRetention ||
		config.Retention%time.Millisecond != 0 {
		return nil, ErrInvalidConfig
	}
	var highWaterMS int64
	if !config.ClockHighWater.IsZero() {
		highWaterMS = config.ClockHighWater.UnixMilli()
		if highWaterMS < 0 {
			return nil, ErrInvalidConfig
		}
	}
	retentionMS := int64(config.Retention / time.Millisecond)
	var fingerprintData [8 * 3]byte
	binary.BigEndian.PutUint64(fingerprintData[:8], uint64(retentionMS))
	binary.BigEndian.PutUint64(fingerprintData[8:16], uint64(config.MaxEntries))
	binary.BigEndian.PutUint64(fingerprintData[16:24], config.MaxBytes)
	h := sha256.New()
	_, _ = h.Write([]byte("lantern-receipt-policy-v1\x00"))
	_, _ = h.Write(fingerprintData[:])
	var fingerprint [sha256.Size]byte
	copy(fingerprint[:], h.Sum(nil))
	store := &Store{
		externalAdmission: externalAdmission,
		epoch:             config.Epoch,
		retentionMS:       retentionMS,
		maxEntries:        config.MaxEntries,
		maxBytes:          config.MaxBytes,
		fingerprint:       fingerprint,
		highWaterMS:       highWaterMS,
	}
	if !externalAdmission {
		store.receipts = make(map[ID]Receipt)
		store.deadlines = newDeadlineIndex()
		store.groups = make(map[GroupID]*groupReceiptRows)
		store.contributions = make(map[ContribID]ID)
	}
	return store, nil
}

// NewWithClockHighWaterSink binds a synchronous persistence boundary before
// any Store operation is visible. New remains available for detached tests;
// a durable serving owner must also prove that the sink resumes the same
// epoch, policy, and WAL cut before using this Store.
func NewWithClockHighWaterSink(config Config, sink ClockHighWaterSink) (*Store, error) {
	s, err := New(config)
	if err != nil {
		return nil, err
	}
	if err := s.attachClockHighWaterSink(sink); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) attachClockHighWaterSink(sink ClockHighWaterSink) error {
	if sink == nil {
		return ErrInvalidConfig
	}
	if err := sink(s.highWaterMS); err != nil {
		return errors.Join(ErrHighWaterPersistence, err)
	}
	s.highWaterSink = sink
	return nil
}

func (s *Store) Epoch() Epoch { return s.epoch }

func (s *Store) PolicyFingerprint() [sha256.Size]byte { return s.fingerprint }

// Begin takes the receipt lock for one in-memory bookkeeping attempt. The
// caller must defer Abort and call Commit only after Classify, Reserve, Stage,
// and a successful external WAL commit. The observed clock high-water
// advances independently of transaction commit.
func (s *Store) Begin(now time.Time) (*Tx, error) {
	s.mu.Lock()
	effective, err := s.advanceLocked(now)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.expireLocked(effective)
	return &Tx{store: s, effectiveMS: effective, usedEntries: len(s.receipts), usedBytes: s.bytes}, nil
}

// ClockHighWaterMillis returns the monotonic wall sampled by Begin. The
// transaction remains the single owner of the Store lock, so callers can use
// this value to align an enclosing commit clock without a second Store read.
func (tx *Tx) ClockHighWaterMillis() (int64, error) {
	if tx == nil || tx.closed {
		return 0, ErrTransactionState
	}
	return tx.effectiveMS, nil
}

// Lookup is read-only with respect to live receipts. It advances the clock
// high-water and evicts only receipts already past their own deadline. A
// retained exact old-epoch receipt may answer Confirmed, but an absent
// old-epoch ID is never executable or reported NotYetObserved.
func (s *Store) Lookup(id ID, now time.Time) (Status, Receipt, error) {
	_, observations, err := s.ObserveMany([]ID{id}, now)
	if err != nil {
		return 0, Receipt{}, err
	}
	return observations[0].Status, observations[0].Receipt, nil
}

// ObserveMany validates every ID against one prospective effective clock
// before persisting that clock, expiring evidence, or performing any lookup.
// It then advances the Store clock once, expires rows once, and returns
// request-index-aligned observations. An empty ID list is valid and is used by
// capability preflight to sample the authoritative clock.
func (s *Store) ObserveMany(ids []ID, now time.Time) (time.Time, []Observation, error) {
	if s.externalAdmission && len(ids) != 0 {
		return time.Time{}, nil, ErrTransactionState
	}
	return s.ObserveManyFrom(ids, now, func(id ID, _ Epoch, _ int64, _ time.Time) (Receipt, bool, error) {
		receipt, found := s.receipts[id]
		if found {
			receipt = cloneReceipt(receipt)
		}
		return receipt, found, nil
	})
}

// ObserveManyFrom applies the Store's observation rules to receipts from a
// caller-owned committed cut. The first lookup runs only after validating the
// whole request and persisting its effective clock. All lookups run while the
// Store lock is held, so the caller can pin one cut at that clock and read from
// it without another Store clock advance. The callback must return owned
// evidence and must not reenter the Store. The caller owns the pin's lifetime.
func (s *Store) ObserveManyFrom(
	ids []ID,
	now time.Time,
	lookup func(id ID, epoch Epoch, issuedMillis int64, effective time.Time) (Receipt, bool, error),
) (time.Time, []Observation, error) {
	var observations []Observation
	clock, err := s.VisitObservationsFrom(ids, now, lookup, func(i int, observation Observation) {
		if observations == nil {
			observations = make([]Observation, len(ids))
		}
		observations[i] = observation
	})
	if err != nil {
		return time.Time{}, nil, err
	}
	if observations == nil {
		return clock, []Observation{}, nil
	}
	return clock, observations, nil
}

// VisitObservationsFrom classifies one request on the same clock and cut as
// ObserveManyFrom. The visitor may keep bounded projections; the request has
// no successful result until the entire visit completes. Both callbacks run
// under the Store lock and must not reenter it.
func (s *Store) VisitObservationsFrom(
	ids []ID,
	now time.Time,
	lookup func(id ID, epoch Epoch, issuedMillis int64, effective time.Time) (Receipt, bool, error),
	visit func(index int, observation Observation),
) (time.Time, error) {
	type identity struct {
		epoch  Epoch
		issued int64
	}
	identities := make([]identity, len(ids))
	for i, id := range ids {
		epoch, issued, err := id.parts()
		if err != nil {
			return time.Time{}, err
		}
		identities[i] = identity{epoch: epoch, issued: issued}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	effective, err := s.effectiveHighWaterLocked(now)
	if err != nil {
		return time.Time{}, err
	}
	for _, identity := range identities {
		if identity.issued > math.MaxInt64-s.retentionMS ||
			tooFarFuture(identity.issued, effective) {
			return time.Time{}, ErrInvalidID
		}
	}
	if err := s.persistHighWaterLocked(effective); err != nil {
		return time.Time{}, err
	}
	s.expireLocked(effective)

	clock := time.UnixMilli(effective)
	var unknown uint64
	for i, id := range ids {
		identity := identities[i]
		receipt, found, err := lookup(id, identity.epoch, identity.issued, clock)
		if err != nil {
			return time.Time{}, err
		}
		// Retained old-epoch evidence is authoritative through its own
		// original deadline. Absence in an old epoch never permits execution.
		if found && receipt.DeadlineMillis > effective {
			visit(i, Observation{Status: Confirmed, Receipt: receipt})
			continue
		}
		if found || identity.issued+s.retentionMS <= effective || identity.epoch != s.epoch {
			unknown++
			visit(i, Observation{Status: NoLongerProvable})
			continue
		}
		visit(i, Observation{Status: NotYetObserved})
	}
	s.unknownLookups += unknown
	return clock, nil
}

// WithClock borrows the persisted high-water without advancing it. The caller
// may pin matching committed evidence while the Store lock is held. A pending
// or failed clock write blocks the borrow.
func (s *Store) WithClock(read func(highWaterMillis int64) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.highWaterFault != nil {
		return s.highWaterFault
	}
	return read(s.highWaterMS)
}

// WithStats borrows clock and counters so a durable owner can sample the
// matching active ledger usage while the Store clock is held.
func (s *Store) WithStats(read func(Stats) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.highWaterFault != nil {
		return s.highWaterFault
	}
	return read(s.statsLocked())
}

func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statsLocked()
}

func (s *Store) statsLocked() Stats {
	return Stats{
		Entries:                   len(s.receipts),
		Bytes:                     s.bytes,
		HighWaterMillis:           s.highWaterMS,
		OldestDeadlineMillis:      s.deadlines.oldestMillis(),
		LocalAdmissionRejects:     s.admissionReject,
		ReplicationCapacityStalls: s.replicationCapacityStall,
		NoLongerProvableLookups:   s.unknownLookups,
	}
}

func (s *Store) advanceLocked(now time.Time) (int64, error) {
	effective, err := s.effectiveHighWaterLocked(now)
	if err != nil {
		return 0, err
	}
	if err := s.persistHighWaterLocked(effective); err != nil {
		return 0, err
	}
	return effective, nil
}

func (s *Store) effectiveHighWaterLocked(now time.Time) (int64, error) {
	if s.highWaterFault != nil && s.highWaterRetryMS == 0 {
		return 0, s.highWaterFault
	}
	ms := now.UnixMilli()
	if ms < 0 {
		return 0, ErrInvalidClock
	}
	return max(ms, s.highWaterMS, s.highWaterRetryMS), nil
}

func (s *Store) persistHighWaterLocked(effective int64) error {
	if effective > s.highWaterMS {
		if s.highWaterSink != nil {
			if err := s.highWaterSink(effective); err != nil {
				s.highWaterFault = errors.Join(ErrHighWaterPersistence, err)
				s.highWaterRetryMS = 0
				if errors.Is(err, ErrHighWaterRetryable) {
					s.highWaterRetryMS = effective
				}
				return s.highWaterFault
			}
		}
		s.highWaterMS = effective
		s.highWaterFault = nil
		s.highWaterRetryMS = 0
	}
	return nil
}

func tooFarFuture(issued, now int64) bool {
	return issued > now && issued-now > freshWindowMS
}

func (s *Store) expireLocked(nowMS int64) {
	for s.deadlines.Len() > 0 && s.deadlines.oldestMillis() <= nowMS {
		expired := s.deadlines.popOldest()
		r, ok := s.receipts[expired.id]
		if !ok {
			panic("mutationreceipt: deadline heap missing receipt")
		}
		delete(s.receipts, expired.id)
		s.bytes -= r.cost()
		if group := s.groups[r.Group]; group != nil {
			if boundID, bound := group.get(r.Index); bound && boundID == r.ID {
				if group.remove(r.Index) {
					delete(s.groups, r.Group)
				}
			}
		}
		if r.HasContrib {
			delete(s.contributions, r.ContribID)
		}
	}
}

// Tx serializes classification, capacity reservation, hidden staging, and
// rollback. It intentionally holds Store.mu until Commit or Abort. This only
// protects Store's own data; it cannot form an atomic graph/log publication.
type Tx struct {
	store       *Store
	effectiveMS int64
	usedEntries int
	usedBytes   uint64
	intents     []Intent
	staged      []Receipt
	applied     int
	groupAdded  bool
	mode        txMode
	closed      bool
}

type txMode uint8

const (
	txUnclassified txMode = iota
	txFresh
	txDuplicate
	txReserved
	txStaged
	txRejected
)

// Classification describes whether every item is fresh or every item is a
// matching duplicate. A mixed known/unknown call is never partially executed.
type Classification uint8

const (
	Fresh Classification = iota + 1
	Duplicate
)

// Classify checks all IDs and intents before any capacity decision. For a
// matching duplicate it returns deep copies of the exact original results;
// a caller sends those without staging another graph mutation. For Fresh it
// returns nil receipts; the caller may stage graph results and call Reserve.
func (tx *Tx) Classify(intents []Intent) (Classification, []Receipt, error) {
	if tx == nil || tx.closed || tx.store.externalAdmission {
		return 0, nil, ErrTransactionState
	}
	return tx.classify(intents, memoryAdmissionReader{tx.store})
}

func (tx *Tx) classify(intents []Intent, source AdmissionReader) (Classification, []Receipt, error) {
	if tx.closed || tx.mode != txUnclassified {
		return 0, nil, ErrTransactionState
	}
	if len(intents) == 0 || uint64(len(intents)) > math.MaxUint32 {
		return 0, nil, ErrInvalidBatch
	}
	group := intents[0].Group
	if group == (GroupID{}) {
		return 0, nil, ErrInvalidBatch
	}
	seenID := make(map[ID]struct{}, len(intents))
	seenContrib := make(map[ContribID]ID)
	existing := make([]Receipt, len(intents))
	known := 0
	stale := false
	for i, item := range intents {
		if item.Group != group || item.Count != uint32(len(intents)) || item.Index != uint32(i) ||
			item.Kind < PutVertex || item.Kind > CreateEdge || !item.Resource.valid(item.Kind) ||
			(item.Kind == AddEdge) != item.HasContrib ||
			(item.HasContrib && item.ContribID == (ContribID{})) ||
			(!item.HasContrib && item.ContribID != (ContribID{})) {
			return 0, nil, ErrInvalidBatch
		}
		if _, duplicate := seenID[item.ID]; duplicate {
			return 0, nil, ErrInvalidBatch
		}
		seenID[item.ID] = struct{}{}
		if item.HasContrib {
			if other, used := seenContrib[item.ContribID]; used && other != item.ID {
				return 0, nil, ErrContributionConflict
			}
			seenContrib[item.ContribID] = item.ID
		}
		epoch, issued, err := item.ID.parts()
		if err != nil {
			return 0, nil, err
		}
		if issued > math.MaxInt64-tx.store.retentionMS || tooFarFuture(issued, tx.effectiveMS) {
			return 0, nil, ErrInvalidID
		}
		if epoch != tx.store.epoch || issued+tx.store.retentionMS <= tx.effectiveMS {
			return 0, nil, ErrNoLongerProvable
		}
		r, ok, err := source.Receipt(item.ID)
		if err != nil {
			return 0, nil, err
		}
		if ok {
			if r.Intent != item {
				return 0, nil, ErrIntentConflict
			}
			existing[i] = r
			known++
		} else if tx.effectiveMS-issued > freshWindowMS {
			stale = true
		}
	}
	count, groupFound, err := source.Group(group)
	if err != nil {
		return 0, nil, err
	}
	if groupFound {
		if count != uint32(len(intents)) {
			return 0, nil, ErrIntentConflict
		}
		for i, item := range intents {
			priorID, exists, err := source.GroupPosition(group, uint32(i))
			if err != nil {
				return 0, nil, err
			}
			if exists && priorID != item.ID {
				return 0, nil, ErrIntentConflict
			}
		}
	}
	if known == len(intents) {
		tx.mode = txDuplicate
		return Duplicate, existing, nil
	}
	if stale {
		return 0, nil, ErrNotFresh
	}
	if known != 0 {
		return 0, nil, ErrPartialEnvelope
	}
	if groupFound {
		return 0, nil, ErrIntentConflict
	}
	for contrib, id := range seenContrib {
		old, bound, err := source.Contribution(contrib)
		if err != nil {
			return 0, nil, err
		}
		if bound && old != id {
			return 0, nil, ErrContributionConflict
		}
	}
	tx.intents = append([]Intent(nil), intents...)
	for i := range tx.intents {
		tx.intents[i] = cloneIntent(tx.intents[i])
	}
	tx.mode = txFresh
	return Fresh, nil, nil
}

// PrepareCommitted validates and reserves the live receipt rows from an
// already-committed replication envelope. acceptedAtMillis is the trusted
// origin acceptance timestamp, after the caller has bounded its clock skew.
// IDs must have been fresh at that origin cut, but delayed delivery is not
// judged against the follower's current clock. The old-side bound additionally
// admits the HLC's maximum forward skew because the origin can accept an ID
// against its Store wall before stamping the mutation from an observed clock
// floor; the future-side bound remains the ordinary freshness window. Expired
// rows are validated but omitted, while exact live duplicates require no
// additional capacity.
// Conflicts and capacity failures leave the transaction ready only for Abort.
// Like Begin, a validated trusted acceptance time advances the persisted
// clock high-water even when later admission fails or the transaction aborts.
//
// A successful call moves the transaction directly to the reserved state;
// the caller must call Stage before its external WAL commit.
func (tx *Tx) PrepareCommitted(receipts []Receipt, acceptedAtMillis int64) error {
	if tx == nil || tx.closed || tx.store.externalAdmission {
		return ErrTransactionState
	}
	return tx.prepareCommitted(receipts, acceptedAtMillis, nil)
}

// PrepareCommittedFrom validates accepted origin evidence and persists its
// effective clock before borrowing the matching active ledger cut. Borrow
// must call use once while it owns the cut and release the cut before return.
// The Store clock remains locked throughout the attempt.
func (tx *Tx) PrepareCommittedFrom(receipts []Receipt, acceptedAtMillis int64, borrow func(highWater int64, use func(AdmissionCut) error) error) error {
	if borrow == nil {
		return ErrTransactionState
	}
	return tx.prepareCommitted(receipts, acceptedAtMillis, borrow)
}

func (tx *Tx) prepareCommitted(receipts []Receipt, acceptedAtMillis int64, borrow func(int64, func(AdmissionCut) error) error) error {
	if tx == nil || tx.closed || tx.mode != txUnclassified {
		return ErrTransactionState
	}
	s := tx.store
	group, seenContrib, err := s.validateCommitted(receipts, acceptedAtMillis)
	if err != nil {
		return err
	}
	effective, err := s.advanceLocked(time.UnixMilli(acceptedAtMillis))
	if err != nil {
		return err
	}
	tx.effectiveMS = effective
	s.expireLocked(effective)
	if borrow == nil {
		return tx.reserveCommitted(receipts, group, seenContrib, AdmissionCut{
			Reader: memoryAdmissionReader{s}, Entries: uint64(len(s.receipts)), Bytes: s.bytes,
		})
	}
	if err := borrow(effective, func(cut AdmissionCut) error {
		return tx.reserveCommitted(receipts, group, seenContrib, cut)
	}); err != nil {
		tx.mode = txRejected
		return err
	}
	if tx.mode != txReserved {
		tx.mode = txRejected
		return ErrTransactionState
	}
	return nil
}

func (tx *Tx) reserveCommitted(receipts []Receipt, group GroupID, seenContrib map[ContribID]ID, cut AdmissionCut) error {
	if tx.mode != txUnclassified {
		return ErrTransactionState
	}
	if err := tx.validateAdmissionCut(cut); err != nil {
		return err
	}
	s := tx.store
	liveMissing := make([]Receipt, 0, len(receipts))
	liveKnown := 0
	for _, receipt := range receipts {
		item := receipt.Intent
		if receipt.DeadlineMillis <= tx.effectiveMS {
			continue
		}
		prior, found, err := cut.Reader.Receipt(item.ID)
		if err != nil {
			return err
		}
		if found {
			if prior.Intent != item || prior.DeadlineMillis != receipt.DeadlineMillis || prior.LifecycleReduction != receipt.LifecycleReduction ||
				!bytes.Equal(prior.Result, receipt.Result) {
				return ErrIntentConflict
			}
			liveKnown++
			continue
		}
		liveMissing = append(liveMissing, cloneReceipt(receipt))
	}
	count, groupFound, err := cut.Reader.Group(group)
	if err != nil {
		return err
	}
	if groupFound {
		if count != uint32(len(receipts)) {
			return ErrIntentConflict
		}
		for i, receipt := range receipts {
			boundID, exists, err := cut.Reader.GroupPosition(group, uint32(i))
			if err != nil {
				return err
			}
			if exists && boundID != receipt.ID {
				return ErrIntentConflict
			}
		}
	}
	if liveKnown != 0 && len(liveMissing) != 0 {
		return ErrPartialEnvelope
	}
	if liveKnown == 0 && len(liveMissing) != 0 {
		if groupFound {
			return ErrIntentConflict
		}
		for contrib, id := range seenContrib {
			old, bound, err := cut.Reader.Contribution(contrib)
			if err != nil {
				return err
			}
			if bound && old != id {
				return ErrContributionConflict
			}
		}
		if len(liveMissing) > s.maxEntries-int(cut.Entries) {
			s.replicationCapacityStall++
			return ErrCapacity
		}
		var additional uint64
		for _, receipt := range liveMissing {
			cost := receipt.cost()
			if cost > s.maxBytes || additional > s.maxBytes-cost {
				s.replicationCapacityStall++
				return ErrCapacity
			}
			additional += cost
		}
		if additional > s.maxBytes-cut.Bytes {
			s.replicationCapacityStall++
			return ErrCapacity
		}
	}
	tx.intents = make([]Intent, len(liveMissing))
	for i, receipt := range liveMissing {
		tx.intents[i] = receipt.Intent
	}
	tx.staged = liveMissing
	tx.mode = txReserved
	return nil
}

// ValidateCommitted checks the immutable epoch, policy-derived deadlines,
// logical-call shape, and origin-time freshness of a committed envelope. It
// does not inspect or mutate live Store state, so a follower can reject an
// invalid future sequence before admitting it to its pending queue.
func (s *Store) ValidateCommitted(receipts []Receipt, acceptedAtMillis int64) error {
	_, _, err := s.validateCommitted(receipts, acceptedAtMillis)
	return err
}

func (s *Store) validateCommitted(receipts []Receipt, acceptedAtMillis int64) (GroupID, map[ContribID]ID, error) {
	if acceptedAtMillis < 0 || len(receipts) == 0 || uint64(len(receipts)) > math.MaxUint32 {
		return GroupID{}, nil, ErrInvalidBatch
	}
	group := receipts[0].Group
	if group == (GroupID{}) {
		return GroupID{}, nil, ErrInvalidBatch
	}
	seenID := make(map[ID]struct{}, len(receipts))
	seenContrib := make(map[ContribID]ID)
	for i, receipt := range receipts {
		item := receipt.Intent
		if item.Group != group || item.Count != uint32(len(receipts)) || item.Index != uint32(i) ||
			item.Kind < PutVertex || item.Kind > CreateEdge || !item.Resource.valid(item.Kind) ||
			(item.Kind == AddEdge) != item.HasContrib ||
			(item.HasContrib && item.ContribID == (ContribID{})) ||
			(!item.HasContrib && item.ContribID != (ContribID{})) ||
			(item.Kind == DeleteEdgeContribution && !validEdgeContributionDeleteResult(receipt.Result)) || (item.Kind == CreateEdge && !validCreateEdgeResult(receipt.Result)) || !validLifecycleReduction(receipt) {
			return GroupID{}, nil, ErrInvalidBatch
		}
		if _, duplicate := seenID[item.ID]; duplicate {
			return GroupID{}, nil, ErrInvalidBatch
		}
		seenID[item.ID] = struct{}{}
		if item.HasContrib {
			if other, used := seenContrib[item.ContribID]; used && other != item.ID {
				return GroupID{}, nil, ErrContributionConflict
			}
			seenContrib[item.ContribID] = item.ID
		}
		epoch, issued, err := item.ID.parts()
		if err != nil {
			return GroupID{}, nil, err
		}
		if epoch != s.epoch || issued > math.MaxInt64-s.retentionMS ||
			tooFarFuture(issued, acceptedAtMillis) ||
			(issued <= acceptedAtMillis && acceptedAtMillis-issued > committedPastWindowMS) ||
			receipt.DeadlineMillis != issued+s.retentionMS {
			return GroupID{}, nil, ErrInvalidBatch
		}
	}
	return group, seenContrib, nil
}

// Reserve copies all original results and proves that the entire new batch
// fits without evicting any live receipt. It does not publish a result; Stage
// must run before the external WAL commit while this transaction holds mu.
func (tx *Tx) Reserve(results [][]byte) error {
	if tx.closed || tx.mode != txFresh {
		return ErrTransactionState
	}
	if len(results) != len(tx.intents) {
		return ErrInvalidBatch
	}
	s := tx.store
	if len(tx.intents) > s.maxEntries-tx.usedEntries {
		s.admissionReject++
		return ErrCapacity
	}
	var additional uint64
	for i, result := range results {
		if tx.intents[i].Kind == DeleteEdgeContribution && !validEdgeContributionDeleteResult(result) || tx.intents[i].Kind == CreateEdge && !validCreateEdgeResult(result) {
			return ErrInvalidBatch
		}
		cost := (Receipt{Intent: tx.intents[i], Result: result}).cost()
		if cost > s.maxBytes || additional > s.maxBytes-cost {
			s.admissionReject++
			return ErrCapacity
		}
		additional += cost
	}
	if additional > s.maxBytes-tx.usedBytes {
		s.admissionReject++
		return ErrCapacity
	}
	tx.staged = make([]Receipt, len(results))
	for i, result := range results {
		_, issued, _ := tx.intents[i].ID.parts()
		tx.staged[i] = Receipt{
			Intent:         tx.intents[i],
			Result:         append([]byte(nil), result...),
			DeadlineMillis: issued + s.retentionMS,
		}
	}
	tx.mode = txReserved
	return nil
}

// ReplaceReservedResults fills an already capacity-reserved batch without
// changing any result length or allocating. Coordinators with graph-derived
// one-byte results use this after capacity admission but before graph staging
// is made durable.
func (tx *Tx) ReplaceReservedResults(results [][]byte) error {
	if tx.closed || tx.mode != txReserved || len(results) != len(tx.staged) {
		return ErrTransactionState
	}
	for i, result := range results {
		if len(result) != len(tx.staged[i].Result) ||
			(tx.intents[i].Kind == DeleteEdgeContribution && !validEdgeContributionDeleteResult(result)) || (tx.intents[i].Kind == CreateEdge && !validCreateEdgeResult(result)) {
			return ErrInvalidBatch
		}
	}
	for i, result := range results {
		copy(tx.staged[i].Result, result)
	}
	return nil
}

// ReservedUsage returns the exact new entries and bytes covered by Reserve
// or PrepareCommitted. Replacing original result bytes preserves their width.
func (tx *Tx) ReservedUsage() (entries, logicalBytes uint64, err error) {
	if tx == nil || tx.closed || tx.mode != txReserved {
		return 0, 0, ErrTransactionState
	}
	for _, receipt := range tx.staged {
		logicalBytes += receipt.cost()
	}
	return uint64(len(tx.staged)), logicalBytes, nil
}

// ReservedReceipts returns owned copies after exact capacity reservation but
// before Stage mutates the Store's hidden maps. Durable coordinators use this
// to prove their complete WAL envelope is representable before applying any
// receipt or domain mutation.
func (tx *Tx) ReservedReceipts() ([]Receipt, error) {
	if tx == nil || tx.closed || tx.mode != txReserved || tx.applied != 0 {
		return nil, ErrTransactionState
	}
	return cloneReceipts(tx.staged), nil
}

// Stage seals the reserved receipts for WAL. A memory owner also inserts the
// new rows into its private locked ledger. A failed WAL call must be followed
// by Abort.
func (tx *Tx) Stage() error {
	if tx.closed || tx.mode != txReserved {
		return ErrTransactionState
	}
	s := tx.store
	tx.mode = txStaged
	if len(tx.staged) == 0 {
		return nil
	}
	if s.externalAdmission {
		tx.applied = len(tx.staged)
		return nil
	}
	rows := newGroupReceiptRows(tx.intents[0].Count, len(tx.staged))
	s.groups[tx.staged[0].Group] = rows
	tx.groupAdded = true
	for _, r := range tx.staged {
		// Ledger updates happen before the potentially allocating index/map
		// changes. A deferred Abort can unwind this item even if Stage panics.
		s.bytes += r.cost()
		tx.applied++
		s.deadlines.insert(deadlineEntry{id: r.ID, deadlineMS: r.DeadlineMillis})
		s.receipts[r.ID] = r
		rows.put(r.Index, r.ID)
		if r.HasContrib {
			s.contributions[r.ContribID] = r.ID
		}
	}
	return nil
}

// StagedReceipts returns owned copies for an external WAL envelope. It is
// available only after Stage and before Commit/Abort, while the Store lock
// still hides the tentative rows. The caller must serialize these receipts
// with the matching graph mutation before allowing WAL publication.
func (tx *Tx) StagedReceipts() ([]Receipt, error) {
	if tx.closed || tx.mode != txStaged || tx.applied != len(tx.staged) {
		return nil, ErrTransactionState
	}
	return cloneReceipts(tx.staged), nil
}

func cloneReceipts(receipts []Receipt) []Receipt {
	result := make([]Receipt, len(receipts))
	for i, receipt := range receipts {
		result[i] = cloneReceipt(receipt)
	}
	return result
}

func validEdgeContributionDeleteResult(result []byte) bool {
	return len(result) == 1 && result[0] <= 1
}

// Commit has no Store mutation or allocation: releasing mu makes all staged
// rows visible at once to Store readers. Call only after the external WAL
// commits. The caller must separately coordinate graph/log visibility under
// its outer cut gate, and replay committed WAL records before serving after
// a crash. Commit cannot prove those external obligations itself.
func (tx *Tx) Commit() {
	if tx.closed || tx.mode != txStaged || tx.applied != len(tx.staged) {
		panic(ErrTransactionState)
	}
	tx.close()
}

// Abort removes every staged receipt and reverse binding, and restores the
// deadline index and byte ledger in O(touched log n). It leaves expiry of
// already-dead receipts and monotonic clock observation intact. After an
// ambiguous WAL error, this rollback does not prove non-commit; the caller
// must fail-stop/quarantine until recovery establishes the committed cut. It
// is safe to defer and is idempotent after Commit.
func (tx *Tx) Abort() {
	if tx != nil && !tx.closed {
		if tx.mode == txStaged && !tx.store.externalAdmission {
			s := tx.store
			if tx.groupAdded {
				delete(s.groups, tx.staged[0].Group)
			}
			for i := tx.applied - 1; i >= 0; i-- {
				r := tx.staged[i]
				s.deadlines.remove(r.ID)
				delete(s.receipts, r.ID)
				if r.HasContrib {
					delete(s.contributions, r.ContribID)
				}
				s.bytes -= r.cost()
			}
		}
		tx.close()
	}
}

func (tx *Tx) close() {
	tx.closed = true
	tx.intents = nil
	tx.staged = nil
	tx.store.mu.Unlock()
}

func validCreateEdgeResult(result []byte) bool {
	return len(result) == 1 && result[0] >= 1 && result[0] <= 4
}
