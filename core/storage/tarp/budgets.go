// Package tarpstorage configures the Tarp handles used by durable Graph and Search storage.
package tarpstorage

import (
	"fmt"

	"github.com/anaregdesign/tarp"
)

// GraphMaxRecordBytes includes room for a 32-MiB relay frame and its framing.
const GraphMaxRecordBytes = 33 << 20

// GraphTargetSegmentBytes fixes the DATA packing limit used to size a
// staged Graph publication. It is also Tarp's default segment target.
const GraphTargetSegmentBytes = 256 << 20

const (
	searchMaxRecordBytes = 4 << 20
	minimumBTreeBytes    = 1 << 20
	// Tarp charges 128 + len(key) + len(value) for cache admission and
	// 48 + len(key) + len(value) for encoded record admission.
	recordToCacheBytes = 128 - 48
)

// Budgets controls logical Tarp cache and index workspace limits for one
// handle. Zero selects the engine default for that field.
type Budgets struct {
	BTreeMemoryBytes int64
	ValueCacheBytes  int64
}

// GraphOptions keeps Full validation and the existing Graph record limit.
func (b Budgets) GraphOptions() (tarp.Options, error) {
	opts, err := b.options(tarp.Full, GraphMaxRecordBytes)
	opts.TargetSegmentBytes = GraphTargetSegmentBytes
	return opts, err
}

// SearchOptions keeps Indexed validation and the existing Search record limit.
func (b Budgets) SearchOptions() (tarp.Options, error) {
	return b.options(tarp.Indexed, searchMaxRecordBytes)
}

func (b Budgets) options(validation tarp.OpenValidation, maxRecordBytes int64) (tarp.Options, error) {
	if b.BTreeMemoryBytes != 0 && b.BTreeMemoryBytes < minimumBTreeBytes {
		return tarp.Options{}, fmt.Errorf("%w: B+tree budget must be zero or at least %d bytes", tarp.ErrInvalidOptions, minimumBTreeBytes)
	}
	minimumValueCacheBytes := maxRecordBytes + recordToCacheBytes
	if b.ValueCacheBytes != 0 && b.ValueCacheBytes < minimumValueCacheBytes {
		return tarp.Options{}, fmt.Errorf("%w: value-cache budget must be zero or at least %d bytes to preserve maximum record size", tarp.ErrInvalidOptions, minimumValueCacheBytes)
	}
	return tarp.Options{
		IndexMode:              tarp.IndexBTree,
		OpenValidation:         validation,
		MaxRecordBytes:         maxRecordBytes,
		BTreeMemoryBudgetBytes: b.BTreeMemoryBytes,
		ValueCacheBudgetBytes:  b.ValueCacheBytes,
	}, nil
}
