package mutationreceipt

import (
	"bytes"
	"errors"
)

// RetiredSnapshotValidator checks a same-clock retired stream with epochs and
// operation IDs in strictly increasing order. It retains only counters and the
// current epoch's group and contribution identities, bounded by both the
// original epoch and aggregate entry limits. It never retains receipt payloads.
//
// The caller verifies the persisted policy fingerprints and the completeness of
// the stream against its durable witness. Discard the validator after an error.
type RetiredSnapshotValidator struct {
	config    RetiredCatalogConfig
	highWater int64
	entries   int
	bytes     uint64

	policy        RetiredEpochPolicy
	epochEntries  int
	epochBytes    uint64
	previousID    ID
	relationships snapshotRelationships
}

func NewRetiredSnapshotValidator(config RetiredCatalogConfig) (*RetiredSnapshotValidator, error) {
	highWater, err := validateRetiredCatalogConfig(config)
	if err != nil {
		return nil, err
	}
	return &RetiredSnapshotValidator{config: config, highWater: highWater}, nil
}

// Add validates one live row with its original epoch policy.
func (v *RetiredSnapshotValidator) Add(policy RetiredEpochPolicy, receipt Receipt) error {
	if policy.Epoch == v.config.ActiveEpoch {
		return ErrActiveEpochReceipt
	}
	if v.policy.Epoch == (Epoch{}) || policy.Epoch != v.policy.Epoch {
		if v.policy.Epoch != (Epoch{}) && bytes.Compare(v.policy.Epoch[:], policy.Epoch[:]) >= 0 {
			return ErrInvalidRetiredCatalogSnapshot
		}
		if _, err := New(Config{
			Epoch: policy.Epoch, Retention: policy.Retention, MaxEntries: policy.MaxEntries,
			MaxBytes: policy.MaxBytes, ClockHighWater: v.config.ClockHighWater,
		}); err != nil {
			return errors.Join(ErrInvalidRetiredCatalogSnapshot, err)
		}
		v.policy = policy
		v.epochEntries, v.epochBytes, v.previousID = 0, 0, ID{}
		v.relationships = newSnapshotRelationships()
	} else if policy != v.policy {
		return ErrInvalidRetiredCatalogSnapshot
	}

	cost := receipt.cost()
	if v.entries >= v.config.MaxEntries || cost > v.config.MaxBytes-v.bytes {
		return ErrRetiredCatalogCapacity
	}
	if v.epochEntries >= v.policy.MaxEntries || cost > v.policy.MaxBytes-v.epochBytes ||
		v.epochEntries != 0 && bytes.Compare(v.previousID[:], receipt.ID[:]) >= 0 {
		return errors.Join(ErrInvalidRetiredCatalogSnapshot, ErrInvalidSnapshot)
	}
	if err := validateSnapshotReceipt(receipt, policy.Epoch, policy.Retention.Milliseconds(), v.highWater); err != nil {
		return errors.Join(ErrInvalidRetiredCatalogSnapshot, err)
	}
	if err := v.relationships.add(receipt); err != nil {
		return errors.Join(ErrInvalidRetiredCatalogSnapshot, err)
	}
	if receipt.Result != nil && len(receipt.Result) == 0 {
		return ErrInvalidRetiredCatalogSnapshot
	}

	v.previousID = receipt.ID
	v.entries++
	v.bytes += cost
	v.epochEntries++
	v.epochBytes += cost
	return nil
}
