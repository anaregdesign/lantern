package query

import (
	"context"

	"github.com/anaregdesign/lantern/core/search"
)

// Reader is the publication-aware read boundary consumed by Engine. It never
// exposes a backend or a graph value borrowed from storage.
type Reader[Hit comparable] interface {
	// Capture applies the caller's read consistency checks and may repeat the
	// search after a publication conflict. It must preserve ctx's authorization
	// view and transfer ownership of each hit and payload before releasing the
	// read cut. Return cut failures as errors and backend failures in
	// CaptureResult so publication faults retain priority.
	Capture(ctx context.Context, spec Spec) (CaptureResult[Hit], error)
	// ReadPage checks the same public-read availability around a retained page.
	// It must call capture at most once: session paging also updates its LRU.
	ReadPage(capture func() error) error
}

// Spec is one bounded, already validated search over the authorized context.
type Spec struct {
	MaxQueryBytes         int
	Query                 string
	Limit                 int // ranked candidates, including a truncation witness
	FirstPageLimit        int
	ContinuationByteLimit int64
	Prefix                string
	Options               search.MatchOptions
	Phrase                bool
	Budget                search.Budget
	FullVertex            bool
	ReserveOutput         func(uint64) error
}

// CaptureResult owns the final attempt's hits, work record and backend error.
// It never combines partial results from optimistic attempts.
type CaptureResult[Hit comparable] struct {
	Hits         []Hit
	Stats        search.Stats
	BackendError error
	More         bool // ranked hits were omitted from the owned projection
	// Settle optionally transfers the pre-admitted first page after cursor
	// publication, or releases the workspace if this capture is discarded.
	// Failed page settlement leaves credit available for discard.
	Settle func(keepPage bool) error
}

// HitOwnership describes the caller's already detached hit representation.
// The zero Hit represents an empty slot. Bytes must charge the hit's exact
// established session cost and Clone must detach any mutable payloads.
type HitOwnership[Hit comparable] struct {
	Bytes func(Hit) int64
	Clone func(Hit) Hit
}
