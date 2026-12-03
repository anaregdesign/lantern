package mutationreceipt

import "bytes"

// ActiveSnapshotValidator checks one ordered, same-clock active snapshot
// without retaining any original result bytes. The caller verifies completeness.
// Discard the validator after an error.
type ActiveSnapshotValidator struct {
	config        Config
	highWater     int64
	entries       int
	bytes         uint64
	previousID    ID
	relationships snapshotRelationships
}

// NewActiveSnapshotValidator binds the header to the exact active policy.
func NewActiveSnapshotValidator(config Config, header Snapshot) (*ActiveSnapshotValidator, error) {
	if len(header.Receipts) != 0 {
		return nil, ErrInvalidSnapshot
	}
	if err := ValidateCanonicalSnapshot(config, header); err != nil {
		return nil, err
	}
	return &ActiveSnapshotValidator{
		config: config, highWater: header.ClockHighWaterMillis, relationships: newSnapshotRelationships(),
	}, nil
}

// Add verifies one live receipt, its aggregate capacity and its relationships.
func (v *ActiveSnapshotValidator) Add(receipt Receipt) error {
	cost := receipt.cost()
	if v.entries >= v.config.MaxEntries || cost > v.config.MaxBytes-v.bytes ||
		v.entries != 0 && bytes.Compare(v.previousID[:], receipt.ID[:]) >= 0 {
		return ErrInvalidSnapshot
	}
	if err := ValidateActiveSnapshotRow(v.config, v.highWater, receipt); err != nil {
		return err
	}
	if err := v.relationships.add(receipt); err != nil {
		return err
	}
	v.entries++
	v.bytes += cost
	v.previousID = receipt.ID
	return nil
}
