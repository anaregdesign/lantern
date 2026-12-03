package dataruntime

import (
	"errors"
	"sync"
	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
)

// retiredReceiptCatalogSlot supports standalone in-memory receipt fixtures.
// Production baselines install the retired rows in the selected Tarp generation.
type retiredReceiptCatalogSlot struct {
	mu                sync.Mutex
	catalog           *mutationreceipt.RetiredCatalog
	activeEpoch       mutationreceipt.Epoch
	policyFingerprint [32]byte
	maxEntries        int
	maxBytes          uint64
	highWaterMillis   int64
}

func newRetiredReceiptCatalogSlot(
	policy mutationreceipt.Config,
	activeHighWaterMillis int64,
	state mutationreceipt.RetiredCatalogSnapshot,
) (*retiredReceiptCatalogSlot, error) {
	config, fingerprint, err := retiredCatalogConfig(policy, activeHighWaterMillis)
	if err != nil {
		return nil, err
	}
	if state.ClockHighWaterMillis > activeHighWaterMillis {
		return nil, mutationreceipt.ErrRetiredCatalogClockRollback
	}
	catalog, err := mutationreceipt.NewRetiredCatalogFromSnapshot(config, state)
	if err != nil {
		return nil, err
	}
	canonical, err := catalog.Snapshot(time.UnixMilli(activeHighWaterMillis))
	if err != nil {
		return nil, err
	}
	return &retiredReceiptCatalogSlot{
		catalog:           catalog,
		activeEpoch:       policy.Epoch,
		policyFingerprint: fingerprint,
		maxEntries:        policy.MaxEntries,
		maxBytes:          policy.MaxBytes,
		highWaterMillis:   canonical.ClockHighWaterMillis,
	}, nil
}

func newEmptyRetiredReceiptCatalogSlot(
	policy mutationreceipt.Config,
	activeHighWaterMillis int64,
) (*retiredReceiptCatalogSlot, error) {
	config, _, err := retiredCatalogConfig(policy, activeHighWaterMillis)
	if err != nil {
		return nil, err
	}
	catalog, err := mutationreceipt.NewRetiredCatalog(config)
	if err != nil {
		return nil, err
	}
	state, err := catalog.Snapshot(time.UnixMilli(activeHighWaterMillis))
	if err != nil {
		return nil, err
	}
	return newRetiredReceiptCatalogSlot(policy, activeHighWaterMillis, state)
}

func retiredCatalogConfig(
	policy mutationreceipt.Config,
	highWaterMillis int64,
) (mutationreceipt.RetiredCatalogConfig, [32]byte, error) {
	if highWaterMillis < 0 {
		return mutationreceipt.RetiredCatalogConfig{}, [32]byte{}, mutationreceipt.ErrInvalidClock
	}
	validated, err := mutationreceipt.New(clearReceiptClockHighWater(policy))
	if err != nil {
		return mutationreceipt.RetiredCatalogConfig{}, [32]byte{}, err
	}
	return mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch:    policy.Epoch,
		MaxEntries:     policy.MaxEntries,
		MaxBytes:       policy.MaxBytes,
		ClockHighWater: time.UnixMilli(highWaterMillis),
	}, validated.PolicyFingerprint(), nil
}

func (s *retiredReceiptCatalogSlot) initializeIfNeeded(
	policy mutationreceipt.Config,
	activeHighWaterMillis int64,
) error {
	if s == nil {
		return errors.New("service: retired receipt catalog slot is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.catalog != nil {
		return s.validatePolicyLocked(policy)
	}
	initialized, err := newEmptyRetiredReceiptCatalogSlot(policy, activeHighWaterMillis)
	if err != nil {
		return err
	}
	s.catalog = initialized.catalog
	s.activeEpoch = initialized.activeEpoch
	s.policyFingerprint = initialized.policyFingerprint
	s.maxEntries = initialized.maxEntries
	s.maxBytes = initialized.maxBytes
	s.highWaterMillis = initialized.highWaterMillis
	return nil
}

func (s *retiredReceiptCatalogSlot) snapshot(
	policy mutationreceipt.Config,
	activeHighWaterMillis int64,
) (mutationreceipt.RetiredCatalogSnapshot, error) {
	if s == nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, errors.New("service: retired receipt catalog slot is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkSnapshotClockLocked(policy, activeHighWaterMillis); err != nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, err
	}
	state, err := s.catalog.Snapshot(time.UnixMilli(activeHighWaterMillis))
	if err != nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, err
	}
	if activeHighWaterMillis != state.ClockHighWaterMillis {
		return mutationreceipt.RetiredCatalogSnapshot{}, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	s.highWaterMillis = activeHighWaterMillis
	return state, nil
}

func (s *retiredReceiptCatalogSlot) checkSnapshotClockLocked(policy mutationreceipt.Config, activeHighWaterMillis int64) error {
	if s.catalog == nil {
		return errors.New("service: retired receipt catalog slot is uninitialized")
	}
	if err := s.validatePolicyLocked(policy); err != nil {
		return err
	}
	if activeHighWaterMillis < s.highWaterMillis {
		return mutationreceipt.ErrRetiredCatalogClockRollback
	}
	return nil
}

func (s *retiredReceiptCatalogSlot) lookupMany(
	policy mutationreceipt.Config,
	ids []mutationreceipt.ID,
	highWater time.Time,
) ([]mutationreceipt.Observation, error) {
	if s == nil {
		return nil, errors.New("service: retired receipt catalog slot is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.catalog == nil {
		return nil, errors.New("service: retired receipt catalog slot is uninitialized")
	}
	if err := s.validatePolicyLocked(policy); err != nil {
		return nil, err
	}
	highWaterMillis := highWater.UnixMilli()
	if highWaterMillis < s.highWaterMillis {
		return nil, mutationreceipt.ErrRetiredCatalogClockRollback
	}
	observations, err := s.catalog.LookupMany(ids, highWater)
	if err != nil {
		return nil, err
	}
	s.highWaterMillis = highWaterMillis
	return observations, nil
}

func (s *retiredReceiptCatalogSlot) validatePolicyLocked(policy mutationreceipt.Config) error {
	_, fingerprint, err := retiredCatalogConfig(policy, s.highWaterMillis)
	if err != nil {
		return err
	}
	if s.activeEpoch != policy.Epoch ||
		s.policyFingerprint != fingerprint ||
		s.maxEntries != policy.MaxEntries ||
		s.maxBytes != policy.MaxBytes {
		return mutationreceipt.ErrInvalidRetiredCatalogConfig
	}
	return nil
}
