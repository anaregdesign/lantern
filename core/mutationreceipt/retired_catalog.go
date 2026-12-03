package mutationreceipt

import (
	"bytes"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"
)

const retiredCatalogSnapshotVersion = 1

var (
	ErrInvalidRetiredCatalogConfig   = errors.New("mutationreceipt: invalid retired receipt catalog policy")
	ErrInvalidRetiredCatalogSnapshot = errors.New("mutationreceipt: invalid retired receipt catalog snapshot")
	ErrRetiredCatalogCapacity        = errors.New("mutationreceipt: retired receipt catalog capacity exceeded")
	ErrRetiredCatalogClockRollback   = errors.New("mutationreceipt: retired receipt catalog clock rollback")
	ErrActiveEpochReceipt            = errors.New("mutationreceipt: active-epoch receipt must be routed to the active store")
)

// RetiredCatalogConfig supplies the current active epoch, aggregate bounds,
// and effective clock floor for a read-only retired receipt catalog.
type RetiredCatalogConfig struct {
	ActiveEpoch    Epoch
	MaxEntries     int
	MaxBytes       uint64
	ClockHighWater time.Time
}

// RetiredEpochPolicy is the immutable Store policy that originally admitted
// one retired epoch's receipts. Its fingerprint remains in State and is
// recomputed during import.
type RetiredEpochPolicy struct {
	Epoch      Epoch
	Retention  time.Duration
	MaxEntries int
	MaxBytes   uint64
}

// RetiredEpochSnapshot contains one retired epoch's original policy and exact
// known receipt rows. State must use the enclosing catalog clock high-water.
type RetiredEpochSnapshot struct {
	Policy RetiredEpochPolicy
	State  Snapshot
}

// RetiredCatalogSnapshot is a deterministic, detached copy of all still-live
// retired receipt evidence. Epochs and each epoch's receipt IDs are strictly
// sorted. Empty epoch members are invalid.
type RetiredCatalogSnapshot struct {
	Version              uint32
	ClockHighWaterMillis int64
	Epochs               []RetiredEpochSnapshot
}

// RetiredCatalog is an immutable, bounded set of exact retired-epoch receipt
// evidence. Only its effective clock high-water advances. It has no admission,
// logical-call, contribution, or deadline-eviction indexes and cannot
// authorize a mutation.
type RetiredCatalog struct {
	mu          sync.Mutex
	activeEpoch Epoch
	maxEntries  int
	maxBytes    uint64
	highWaterMS int64
	epochs      map[Epoch]retiredCatalogEpoch
}

type retiredCatalogEpoch struct {
	policy      RetiredEpochPolicy
	fingerprint [32]byte
	receipts    map[ID]Receipt
}

// RetiredCatalogSnapshotFromActive converts one complete active Store
// snapshot into detached retired-epoch evidence without pruning it. A later
// NewRetiredCatalogFromUnion call therefore charges the original raw rows
// against the destination's aggregate bounds before applying its newer clock
// high-water.
func RetiredCatalogSnapshotFromActive(
	config Config,
	state Snapshot,
) (RetiredCatalogSnapshot, error) {
	store, err := NewFromSnapshot(config, state)
	if err != nil {
		return RetiredCatalogSnapshot{}, err
	}
	configuredHighWater := int64(0)
	if !config.ClockHighWater.IsZero() {
		configuredHighWater = config.ClockHighWater.UnixMilli()
	}
	if configuredHighWater != state.ClockHighWaterMillis {
		return RetiredCatalogSnapshot{}, ErrInvalidSnapshot
	}
	canonical, err := store.Snapshot()
	if err != nil {
		return RetiredCatalogSnapshot{}, err
	}
	snapshot := RetiredCatalogSnapshot{
		Version:              retiredCatalogSnapshotVersion,
		ClockHighWaterMillis: canonical.ClockHighWaterMillis,
	}
	if len(canonical.Receipts) == 0 {
		return snapshot, nil
	}
	snapshot.Epochs = []RetiredEpochSnapshot{{
		Policy: RetiredEpochPolicy{
			Epoch:      config.Epoch,
			Retention:  config.Retention,
			MaxEntries: config.MaxEntries,
			MaxBytes:   config.MaxBytes,
		},
		State: canonical,
	}}
	return snapshot, nil
}

// NewRetiredCatalog returns an empty catalog. Retired evidence is installed
// only by constructing a new catalog from a complete validated snapshot.
func NewRetiredCatalog(config RetiredCatalogConfig) (*RetiredCatalog, error) {
	highWaterMS, err := validateRetiredCatalogConfig(config)
	if err != nil {
		return nil, err
	}
	return &RetiredCatalog{
		activeEpoch: config.ActiveEpoch,
		maxEntries:  config.MaxEntries,
		maxBytes:    config.MaxBytes,
		highWaterMS: highWaterMS,
		epochs:      make(map[Epoch]retiredCatalogEpoch),
	}, nil
}

func validateRetiredCatalogConfig(config RetiredCatalogConfig) (int64, error) {
	highWaterMS, err := retiredCatalogClockMillis(config.ClockHighWater)
	if config.ActiveEpoch == (Epoch{}) || config.MaxEntries <= 0 || config.MaxBytes == 0 || err != nil {
		return 0, ErrInvalidRetiredCatalogConfig
	}
	return highWaterMS, nil
}

// ValidateCanonicalRetiredCatalogSnapshot checks exact same-clock rows
// without pruning any retained receipt or changing its opaque result.
// Empty outer epoch slices may be nil or non-nil.
func ValidateCanonicalRetiredCatalogSnapshot(config RetiredCatalogConfig, state RetiredCatalogSnapshot) error {
	catalog, err := NewRetiredCatalog(config)
	if err != nil {
		return err
	}
	if err := catalog.validateSnapshot(state); err != nil {
		return err
	}
	if catalog.highWaterMS != state.ClockHighWaterMillis {
		return ErrInvalidRetiredCatalogSnapshot
	}
	for _, member := range state.Epochs {
		if !hasCanonicalSnapshotResults(member.State) {
			return ErrInvalidRetiredCatalogSnapshot
		}
	}
	return nil
}

// NewRetiredCatalogFromSnapshot atomically validates and imports a complete
// multi-epoch snapshot. The caller's clock high-water may advance the
// snapshot's floor and omit rows that expired in the meantime, but it may
// never move that floor backward.
func NewRetiredCatalogFromSnapshot(config RetiredCatalogConfig, state RetiredCatalogSnapshot) (*RetiredCatalog, error) {
	catalog, err := NewRetiredCatalog(config)
	if err != nil {
		return nil, err
	}
	if err := catalog.validateSnapshot(state); err != nil {
		return nil, err
	}
	for _, member := range state.Epochs {
		capacity := 0
		if catalog.highWaterMS == state.ClockHighWaterMillis {
			capacity = len(member.State.Receipts)
		}
		rows := make(map[ID]Receipt, capacity)
		for _, receipt := range member.State.Receipts {
			if receipt.DeadlineMillis > catalog.highWaterMS {
				rows[receipt.ID] = cloneReceipt(receipt)
			}
		}
		if len(rows) != 0 {
			catalog.epochs[member.Policy.Epoch] = retiredCatalogEpoch{
				policy:      member.Policy,
				fingerprint: member.State.PolicyFingerprint,
				receipts:    rows,
			}
		}
	}
	return catalog, nil
}

// Clone returns a detached copy of the Snapshot, including opaque result bytes.
func (state RetiredCatalogSnapshot) Clone() RetiredCatalogSnapshot {
	state.Epochs = slices.Clone(state.Epochs)
	for i := range state.Epochs {
		receipts := state.Epochs[i].State.Receipts
		if receipts != nil {
			state.Epochs[i].State.Receipts = cloneReceipts(receipts)
		}
	}
	return state
}

func (c *RetiredCatalog) validateSnapshot(state RetiredCatalogSnapshot) error {
	if state.Version != retiredCatalogSnapshotVersion || state.ClockHighWaterMillis < 0 {
		return ErrInvalidRetiredCatalogSnapshot
	}
	if c.highWaterMS < state.ClockHighWaterMillis {
		return ErrRetiredCatalogClockRollback
	}
	if len(state.Epochs) > c.maxEntries {
		return ErrRetiredCatalogCapacity
	}

	inputEntries := 0
	inputBytes := uint64(0)
	var previousEpoch Epoch
	for i, member := range state.Epochs {
		epoch := member.Policy.Epoch
		if member.State.Epoch != epoch ||
			member.State.ClockHighWaterMillis != state.ClockHighWaterMillis ||
			len(member.State.Receipts) == 0 {
			return ErrInvalidRetiredCatalogSnapshot
		}
		if epoch == c.activeEpoch {
			return ErrActiveEpochReceipt
		}
		if i != 0 && bytes.Compare(previousEpoch[:], epoch[:]) >= 0 {
			return ErrInvalidRetiredCatalogSnapshot
		}
		previousEpoch = epoch

		if len(member.State.Receipts) > c.maxEntries-inputEntries {
			return ErrRetiredCatalogCapacity
		}
		inputEntries += len(member.State.Receipts)
		for _, receipt := range member.State.Receipts {
			cost := receipt.cost()
			if cost > c.maxBytes || inputBytes > c.maxBytes-cost {
				return ErrRetiredCatalogCapacity
			}
			inputBytes += cost
		}

		epochConfig := Config{
			Epoch:          epoch,
			Retention:      member.Policy.Retention,
			MaxEntries:     member.Policy.MaxEntries,
			MaxBytes:       member.Policy.MaxBytes,
			ClockHighWater: time.UnixMilli(c.highWaterMS),
		}
		if err := ValidateSnapshot(epochConfig, member.State); err != nil {
			return errors.Join(ErrInvalidRetiredCatalogSnapshot, err)
		}
	}
	return nil
}

// NewRetiredCatalogFromUnion returns the exact union of complete retired
// catalog snapshots. Exact duplicate rows are idempotent; conflicting
// policies, receipt evidence, group positions, or contribution bindings fail
// closed. Aggregate capacity is charged to the distinct raw union before the
// caller's clock high-water prunes expired rows. Inputs and existing catalogs
// remain detached and unchanged.
func NewRetiredCatalogFromUnion(
	config RetiredCatalogConfig,
	states ...RetiredCatalogSnapshot,
) (*RetiredCatalog, error) {
	empty, err := NewRetiredCatalog(config)
	if err != nil {
		return nil, err
	}
	for _, state := range states {
		if err := empty.validateSnapshot(state); err != nil {
			return nil, err
		}
	}

	union := make(map[Epoch]*retiredCatalogEpoch)
	entries := 0
	byteCount := uint64(0)
	for _, state := range states {
		for _, member := range state.Epochs {
			epoch := member.Policy.Epoch
			merged := union[epoch]
			if merged == nil {
				merged = &retiredCatalogEpoch{
					policy:      member.Policy,
					fingerprint: member.State.PolicyFingerprint,
					receipts:    make(map[ID]Receipt),
				}
				union[epoch] = merged
			} else if merged.policy != member.Policy {
				return nil, ErrInvalidRetiredCatalogSnapshot
			}

			for _, receipt := range member.State.Receipts {
				if existing, ok := merged.receipts[receipt.ID]; ok {
					if !sameRetiredReceipt(existing, receipt) {
						return nil, ErrInvalidRetiredCatalogSnapshot
					}
					continue
				}
				if entries == empty.maxEntries {
					return nil, ErrRetiredCatalogCapacity
				}
				cost := receipt.cost()
				if cost > empty.maxBytes || byteCount > empty.maxBytes-cost {
					return nil, ErrRetiredCatalogCapacity
				}
				entries++
				byteCount += cost
				// Borrow exact evidence until the final catalog owns the live rows.
				merged.receipts[receipt.ID] = receipt
			}
		}
	}

	epochs := make([]Epoch, 0, len(union))
	for epoch := range union {
		epochs = append(epochs, epoch)
	}
	sortEpochs(epochs)
	canonical := RetiredCatalogSnapshot{
		Version:              retiredCatalogSnapshotVersion,
		ClockHighWaterMillis: empty.highWaterMS,
		Epochs:               make([]RetiredEpochSnapshot, 0, len(epochs)),
	}
	for _, epoch := range epochs {
		merged := union[epoch]
		raw := make([]Receipt, 0, len(merged.receipts))
		for _, receipt := range merged.receipts {
			raw = append(raw, receipt)
		}
		sort.Slice(raw, func(i, j int) bool {
			return bytes.Compare(raw[i].ID[:], raw[j].ID[:]) < 0
		})
		if err := validateSnapshotRelationships(raw); err != nil {
			return nil, errors.Join(ErrInvalidRetiredCatalogSnapshot, err)
		}

		live := make([]Receipt, 0, len(raw))
		for _, receipt := range raw {
			if receipt.DeadlineMillis > empty.highWaterMS {
				live = append(live, receipt)
			}
		}
		if len(live) == 0 {
			continue
		}
		canonical.Epochs = append(canonical.Epochs, RetiredEpochSnapshot{
			Policy: merged.policy,
			State: Snapshot{
				Version:              snapshotVersion,
				Epoch:                epoch,
				PolicyFingerprint:    merged.fingerprint,
				ClockHighWaterMillis: empty.highWaterMS,
				Receipts:             live,
			},
		})
	}
	return NewRetiredCatalogFromSnapshot(config, canonical)
}

// Lookup returns Confirmed only for an exact known receipt that remains live
// at the supplied nondecreasing clock high-water. Every absent or expired
// retired ID is NoLongerProvable. Active-epoch IDs must be routed elsewhere.
func (c *RetiredCatalog) Lookup(id ID, highWater time.Time) (Status, Receipt, error) {
	observations, err := c.LookupMany([]ID{id}, highWater)
	if err != nil {
		return 0, Receipt{}, err
	}
	return observations[0].Status, observations[0].Receipt, nil
}

// LookupMany advances the catalog clock once and returns request-index-aligned
// retired evidence. Active-epoch IDs are rejected as a whole so callers
// cannot accidentally bypass the mutable Store.
func (c *RetiredCatalog) LookupMany(ids []ID, highWater time.Time) ([]Observation, error) {
	epochs := make([]Epoch, len(ids))
	for i, id := range ids {
		epoch, _, err := id.parts()
		if err != nil {
			return nil, err
		}
		if epoch == c.activeEpoch {
			return nil, ErrActiveEpochReceipt
		}
		epochs[i] = epoch
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.advanceLocked(highWater); err != nil {
		return nil, err
	}
	observations := make([]Observation, len(ids))
	for i, id := range ids {
		retired, ok := c.epochs[epochs[i]]
		if !ok {
			observations[i].Status = NoLongerProvable
			continue
		}
		receipt, ok := retired.receipts[id]
		if !ok || receipt.DeadlineMillis <= c.highWaterMS {
			observations[i].Status = NoLongerProvable
			continue
		}
		observations[i] = Observation{
			Status: Confirmed, Receipt: cloneReceipt(receipt),
		}
	}
	return observations, nil
}

// Snapshot returns a deterministic deep copy at the supplied nondecreasing
// clock high-water. Expired rows and the now-empty epoch members they belonged
// to are omitted without mutating the catalog's bounded immutable evidence.
func (c *RetiredCatalog) Snapshot(highWater time.Time) (RetiredCatalogSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.advanceLocked(highWater); err != nil {
		return RetiredCatalogSnapshot{}, err
	}

	state := RetiredCatalogSnapshot{
		Version:              retiredCatalogSnapshotVersion,
		ClockHighWaterMillis: c.highWaterMS,
		Epochs:               make([]RetiredEpochSnapshot, 0, len(c.epochs)),
	}
	epochs := make([]Epoch, 0, len(c.epochs))
	for epoch := range c.epochs {
		epochs = append(epochs, epoch)
	}
	sortEpochs(epochs)

	entryCount := 0
	byteCount := uint64(0)
	for _, epoch := range epochs {
		member := c.epochs[epoch]
		receipts := make([]Receipt, 0, len(member.receipts))
		for _, receipt := range member.receipts {
			if receipt.DeadlineMillis > c.highWaterMS {
				receipts = append(receipts, cloneReceipt(receipt))
			}
		}
		if len(receipts) == 0 {
			continue
		}
		sort.Slice(receipts, func(i, j int) bool {
			return bytes.Compare(receipts[i].ID[:], receipts[j].ID[:]) < 0
		})
		if len(receipts) > c.maxEntries-entryCount {
			return RetiredCatalogSnapshot{}, ErrRetiredCatalogCapacity
		}
		entryCount += len(receipts)
		for _, receipt := range receipts {
			cost := receipt.cost()
			if cost > c.maxBytes || byteCount > c.maxBytes-cost {
				return RetiredCatalogSnapshot{}, ErrRetiredCatalogCapacity
			}
			byteCount += cost
		}
		state.Epochs = append(state.Epochs, RetiredEpochSnapshot{
			Policy: member.policy,
			State: Snapshot{
				Version:              snapshotVersion,
				Epoch:                epoch,
				PolicyFingerprint:    member.fingerprint,
				ClockHighWaterMillis: c.highWaterMS,
				Receipts:             receipts,
			},
		})
	}
	return state, nil
}

// MatchesSnapshot advances the same clock as Snapshot and compares its exact
// canonical result with state without materializing or sorting receipt rows.
// A mismatch still advances the clock. Expired rows remain in the catalog.
func (c *RetiredCatalog) MatchesSnapshot(highWater time.Time, state RetiredCatalogSnapshot) (matches bool, highWaterMillis int64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.advanceLocked(highWater); err != nil {
		return false, 0, err
	}
	epochCount, receiptCount, err := c.liveSnapshotCountsLocked()
	if err != nil {
		return false, 0, err
	}
	highWaterMillis = c.highWaterMS
	if state.Version != retiredCatalogSnapshotVersion || state.ClockHighWaterMillis != highWaterMillis ||
		state.Epochs == nil || len(state.Epochs) != epochCount {
		return false, highWaterMillis, nil
	}
	matchedReceipts := 0
	for i, expected := range state.Epochs {
		epoch := expected.Policy.Epoch
		if i != 0 && bytes.Compare(state.Epochs[i-1].Policy.Epoch[:], epoch[:]) >= 0 {
			return false, highWaterMillis, nil
		}
		member, found := c.epochs[epoch]
		rows := expected.State
		if !found || expected.Policy != member.policy || rows.Version != snapshotVersion || rows.Epoch != epoch ||
			rows.PolicyFingerprint != member.fingerprint || rows.ClockHighWaterMillis != highWaterMillis || len(rows.Receipts) == 0 ||
			len(rows.Receipts) > receiptCount-matchedReceipts {
			return false, highWaterMillis, nil
		}
		for j, want := range rows.Receipts {
			if j != 0 && bytes.Compare(rows.Receipts[j-1].ID[:], want.ID[:]) >= 0 {
				return false, highWaterMillis, nil
			}
			actual, found := member.receipts[want.ID]
			if !found || actual.DeadlineMillis <= highWaterMillis || !sameRetiredReceipt(actual, want) ||
				len(want.Result) == 0 && want.Result != nil {
				return false, highWaterMillis, nil
			}
		}
		matchedReceipts += len(rows.Receipts)
	}
	// The supplied epochs and IDs were unique and matched only live rows.
	// The equal totals therefore also prove no retained row was omitted.
	return matchedReceipts == receiptCount, highWaterMillis, nil
}

// liveSnapshotCountsLocked preserves Snapshot's aggregate cap checks even
// when the caller's expected state is already known to differ.
func (c *RetiredCatalog) liveSnapshotCountsLocked() (epochs, entries int, err error) {
	var byteCount uint64
	for _, member := range c.epochs {
		before := entries
		for _, receipt := range member.receipts {
			if receipt.DeadlineMillis <= c.highWaterMS {
				continue
			}
			cost := receipt.cost()
			if entries >= c.maxEntries || cost > c.maxBytes-byteCount {
				return 0, 0, ErrRetiredCatalogCapacity
			}
			entries++
			byteCount += cost
		}
		if entries != before {
			epochs++
		}
	}
	return epochs, entries, nil
}

func (c *RetiredCatalog) advanceLocked(highWater time.Time) error {
	millis, err := retiredCatalogClockMillis(highWater)
	if err != nil {
		return err
	}
	if millis < c.highWaterMS {
		return ErrRetiredCatalogClockRollback
	}
	c.highWaterMS = millis
	return nil
}

func retiredCatalogClockMillis(highWater time.Time) (int64, error) {
	if highWater.IsZero() {
		return 0, nil
	}
	millis := highWater.UnixMilli()
	if millis < 0 {
		return 0, ErrInvalidClock
	}
	return millis, nil
}

func sortEpochs(epochs []Epoch) {
	sort.Slice(epochs, func(i, j int) bool {
		return bytes.Compare(epochs[i][:], epochs[j][:]) < 0
	})
}

func sameRetiredReceipt(left, right Receipt) bool {
	return left.Intent == right.Intent &&
		left.DeadlineMillis == right.DeadlineMillis && left.LifecycleReduction == right.LifecycleReduction &&
		bytes.Equal(left.Result, right.Result)
}
