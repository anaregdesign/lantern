package graphcache

import (
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/hlc"
)

// causalState is a borrowed view of the target at the caller's cut. A live
// reset, an accepted-expired Put and a retention-limited Delete have different
// lifetimes. Contribution fields describe only the Add identity being edited.
type causalState struct {
	watermark     hlc.Timestamp
	hasWatermark  bool
	barrier       hlc.Timestamp
	tombstone     tombstoneEntry
	contribution  tombstoneEntry
	sourcePresent bool
	unavailable   bool
}

type causalWrite uint8

const (
	resetWrite causalWrite = iota
	barrierWrite
	addWrite
	deleteWrite
	contributionDeleteWrite
)

type causalEffect uint8

const (
	supersededWrite causalEffect = iota
	duplicateSource
	installPayload
	installBarrier
	appendSource
	installDelete
	removeSource
)

// Equal resets may replay. An Add must follow each retained reset strictly.
func (op causalWrite) admits(stamp, floor hlc.Timestamp) bool {
	if op == addWrite {
		return floor.Less(stamp)
	}
	return !stamp.Less(floor)
}

func (op causalWrite) admitsRetained(stamp, barrier hlc.Timestamp, tombstone tombstoneEntry, now time.Time) bool {
	return (barrier == (hlc.Timestamp{}) || op.admits(stamp, barrier)) &&
		(tombstone.ts == (hlc.Timestamp{}) || !cache.IsLiveAt(tombstone.expiration, now) || op.admits(stamp, tombstone.ts))
}

// transition chooses a payload and floor effect before the owner mutates rows
// or endpoints. A targeted Delete addresses only its own identity, even when
// its Add is absent. A retained identity tombstone suppresses every later
// delivery of that Add during D4.
func (s causalState) transition(op causalWrite, stamp hlc.Timestamp, now time.Time) causalEffect {
	if s.unavailable {
		return supersededWrite
	}
	if op == contributionDeleteWrite || op == addWrite {
		deleted := !s.contribution.expiration.IsZero() && now.Before(s.contribution.expiration)
		if op == contributionDeleteWrite {
			if deleted && stamp.Less(s.contribution.ts) {
				return supersededWrite
			}
			return removeSource
		}
		if deleted {
			return supersededWrite
		}
	}
	if !op.admitsRetained(stamp, s.barrier, s.tombstone, now) {
		return supersededWrite
	}
	if s.watermark != (hlc.Timestamp{}) || s.hasWatermark && op != addWrite {
		if !op.admits(stamp, s.watermark) {
			return supersededWrite
		}
	}
	switch op {
	case resetWrite:
		return installPayload
	case barrierWrite:
		return installBarrier
	case addWrite:
		if s.sourcePresent {
			return duplicateSource
		}
		return appendSource
	case deleteWrite:
		return installDelete
	default:
		panic("graphcache: unknown causal operation")
	}
}

func putWriteAt(expiration time.Time, barrier bool, now time.Time) causalWrite {
	if barrier || !cache.IsLiveAt(expiration, now) {
		return barrierWrite
	}
	return resetWrite
}

func (effect causalEffect) putOutcome() PutOutcome {
	switch effect {
	case installPayload:
		return PutOutcomeAppliedAndLive
	case installBarrier:
		return PutOutcomeExpired
	case supersededWrite:
		return PutOutcomeSuperseded
	default:
		panic("graphcache: effect does not belong to Put")
	}
}

// replace computes the retained Delete record after an accepted payload
// transition. Equal-HLC replay can shorten D4, and cannot renew it.
func (old tombstoneEntry) replace(stamp hlc.Timestamp, deadline time.Time) (tombstoneEntry, bool) {
	if stamp == (hlc.Timestamp{}) || old.ts != (hlc.Timestamp{}) && stamp.Less(old.ts) {
		return old, false
	}
	if stamp == old.ts && !old.expiration.IsZero() && old.expiration.Before(deadline) {
		deadline = old.expiration
	}
	return tombstoneEntry{ts: stamp, expiration: deadline}, true
}
