package dataruntime

import (
	"context"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
)

// ReceiptBaselineGraphSource is the native installer's verified, rewindable
// Graph body. A complete iteration reports any integrity or I/O failure.
// The installer owns the source until the final install attempt returns.
type ReceiptBaselineGraphSource interface {
	receiptsnapshot.GraphSource
	// BodyRecords yields deterministic Graph-frame wire bytes. Each byte
	// slice is valid only until its yield returns.
	BodyRecords(context.Context) iter.Seq2[[]byte, error]
	BodyCount() int
	RetainsDanglingEdgeHistory() bool
}

// ReceiptBaselineFormat identifies the canonical whole-state representation
// whose digest is bound to the published receipt generation.
type ReceiptBaselineFormat uint32

const (
	ReceiptBaselineFormatCombined ReceiptBaselineFormat = 1
)

// ReceiptBaselineGraphOwnership determines whether staging may consume graph
// frames. An owned sealed capture lends its receipt sources for the lifetime
// of the install.
type ReceiptBaselineGraphOwnership bool

const (
	BorrowedGraphFrames ReceiptBaselineGraphOwnership = false
	OwnedGraphFrames    ReceiptBaselineGraphOwnership = true
)

// ReceiptBaselineArchiveCodec bridges the runtime to the canonical LANTARCH
// active-section and combined-baseline implementations without making dataruntime
// depend on backup.
// It is an internal composition seam, not a transport or user-facing API.
type ReceiptBaselineArchiveCodec interface {
	// DigestCombinedReceiptBaseline reads the capture without
	// mutating its frames, receipt rows, or origin state.
	DigestCombinedReceiptBaseline(context.Context, ReceiptWholeStateCapture) ([32]byte, uint64, error)
	// StageReceiptBaselineCapture returns an install candidate and canonical
	// graph frames for publication digest calculation and retry. A candidate
	// with PrepareGraph borrows the verified native receipt sections. A
	// materialized candidate owns an independent Store.
	StageReceiptBaselineCapture(
		context.Context,
		ReceiptWholeStateCapture,
		ReceiptBaselineGraphOwnership,
		mutationreceipt.Config,
		time.Duration,
		func(*graphcache.GraphCache[string, *pb.Vertex]) error,
	) (*ReceiptBaselineCandidate, []*pb.SnapshotResponse, error)
}

// ReceiptBaselineCandidate is a validated install image. A native candidate
// borrows its sealed source until the install completes.
// Only ServingRuntime may install it into its identity-stable live objects.
type ReceiptBaselineCandidate struct {
	NamespaceFormat string
	Graph           *graphcache.GraphCache[string, *pb.Vertex]
	// PrepareGraph stages a verified native cut directly. It returns the
	// empty configured candidate and the same time sample for cold restore
	// if the runtime needs a new projection. Each attempt owns a new target.
	PrepareGraph func(context.Context, *graphstore.Generation) (*graphcache.GraphCache[string, *pb.Vertex], time.Time, error)
	// Receipts is set for a materialized Graph candidate.
	Receipts       *mutationreceipt.Store
	ActiveSource   *SealedActiveReceiptSource
	Retired        mutationreceipt.RetiredCatalogSnapshot
	RetiredSource  *SealedRetiredReceiptSource
	Policy         mutationreceipt.Config
	Origins        []OriginState
	OriginSource   *SealedReceiptOriginSource
	CutoffLocalSeq uint64
	CutoffHLC      hlc.Timestamp
}
