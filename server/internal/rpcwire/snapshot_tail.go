package rpcwire

// A finite private tail uses the same reservation token as the live tail.
// The responder declares its accepted local tip before the first mutation and
// sends an explicit completion trailer after all local positions were sent.
const (
	SnapshotTailReserveLive     = "reserve"
	SnapshotTailReserveFinite   = "reserve-finite"
	SnapshotTailFinitePrefix    = "finite."
	SnapshotTailThroughHeader   = "Lantern-Snapshot-Tail-Through"
	SnapshotTailCompleteTrailer = "Lantern-Snapshot-Tail-Complete"
	SnapshotAuthorProofTrailer  = "Lantern-Snapshot-Author-Proof"
	SnapshotTailMaxFiniteSpan   = 4096
)
