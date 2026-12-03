package query

import (
	"crypto/sha256"
	"errors"
)

// MatchMode expresses request intent, including deferring to the configured
// default. Its numbers are part of the established configuration fingerprint.
type MatchMode int32

const (
	MatchDefault MatchMode = iota
	MatchAny
	MatchAll
	MatchMinShould
)

// Projection controls how much of each ranked result the Reader may retain.
type Projection int32

const (
	ProjectionDefault Projection = iota
	ProjectionKeyScore
	ProjectionFullVertex
)

type Options struct {
	MatchMode      MatchMode
	MinShouldMatch uint32
	Fuzziness      uint32
	Phrase         bool
	PrefixTerms    bool
}

// Request describes one logical search on the publication-aware Reader. The
// caller supplies its canonical request identity after limit and projection
// normalization. The callback is used only where a cursor is read or issued.
type Request struct {
	Query, Prefix string
	Limit         uint32
	Options       *Options
	Projection    Projection
	Cursor        []byte
	CursorHash    func(uint32, Projection) ([sha256.Size]byte, error)
}

func (r Request) cursorHash(limit uint32, projection Projection) ([sha256.Size]byte, error) {
	if r.CursorHash == nil {
		return [sha256.Size]byte{}, errors.New("search cursor request identity is unavailable")
	}
	return r.CursorHash(limit, projection)
}

// Page transfers ownership of the returned hit slice and cursor to the caller.
type Page[Hit comparable] struct {
	Hits                []Hit
	NextCursor          []byte
	EffectiveLimit      uint32
	Truncated           bool
	ContinuationLimited bool
}
