package tarpstorage

import (
	"time"

	"github.com/anaregdesign/tarp"
)

// Observation is a point-in-time view of one open Graph or Search handle.
// Engine and cleaner values are sampled independently. A zero Observation
// represents an unavailable handle.
type Observation struct {
	Open                    bool
	BTreeMemoryBudgetBytes  uint64
	Engine                  tarp.Stats
	PinnedRetiredDataBytes  uint64
	PendingReclaimDataBytes uint64 // Estimated DATA savings from the cleaner's obsolete-heavy candidates.
	PinnedReclaimDataBytes  uint64 // Estimated savings deferred by retention pins under pressure.
	GraphReadViews          uint64 // GraphStore-owned views, including old generations
	GraphQueryReadViews     uint64 // The ordinary point, scan, and count subset
	GraphPinnedGenerations  uint64
	// GraphOldestPinnedGenerationAge ages a physical generation from its
	// first uninterrupted pin until the last view closes. It is zero with no pins.
	GraphOldestPinnedGenerationAge time.Duration
	// Retired GraphStore pins belong to physical generations older than the
	// latest acknowledged selector, including replacements in the same logical
	// lineage. The counts are independent of Tarp's retained DATA bytes and
	// are available before a reclaim pass runs.
	GraphRetiredReadViews         uint64
	GraphRetiredQueryReadViews    uint64 // The query subset on retired GraphStore generations
	GraphRetiredPinnedGenerations uint64
	// Age of the oldest uninterrupted pin among retired graph generations.
	GraphOldestRetiredPinAge time.Duration
	// GraphSnapshotGenerationReservations is 1 while a managed Graph Snapshot
	// owns a staged, abandoned, or replaced generation pending logical reclaim.
	GraphSnapshotGenerationReservations uint64
	// Remaining Source pairs and encoded key/value bytes in the same
	// acknowledged retirement descriptor.
	GraphSourceRetirementPendingPairs        uint64
	GraphSourceRetirementPendingEncodedBytes uint64
	// Open files and logical encoded lengths of GraphStore's ordinary
	// oversized update runs, including overlapping merge inputs and output.
	GraphRowRunOpenFiles    uint64
	GraphRowRunEncodedBytes uint64
	// Per-open high waters from the same row-run owner.
	GraphRowRunPeakOpenFiles    uint64
	GraphRowRunPeakEncodedBytes uint64
	// The optional shared volume owner reports aggregate accounted bytes and
	// lifetime quota refusals without exposing filesystem identities.
	GraphScratchVolumeAccountedBytes uint64
	GraphScratchVolumeRefusals       uint64
}

// Observe reads engine accounting and the last cleaner observation without
// taking a snapshot or performing I/O. btreeBudgetBytes is the budget supplied
// to Open, with zero selecting the pinned Tarp B+tree default. Tarp permits
// both samplers during Close.
func Observe(db *tarp.DB, btreeBudgetBytes int64) Observation {
	if db == nil {
		return Observation{}
	}
	if btreeBudgetBytes == 0 {
		btreeBudgetBytes = 128 << 20 // Tarp v0.17.0 B+tree default, absent from Stats.
	}
	stats := db.Stats()
	cleaner := db.AutoCompactionStatus()
	return Observation{
		Open:                    true,
		BTreeMemoryBudgetBytes:  uint64(btreeBudgetBytes),
		Engine:                  stats,
		PinnedRetiredDataBytes:  uint64(max(0, cleaner.PinnedRetiredDataBytes)),
		PendingReclaimDataBytes: cleaner.PendingReclaimDataBytes,
		PinnedReclaimDataBytes:  cleaner.PinnedReclaimDataBytes,
	}
}
