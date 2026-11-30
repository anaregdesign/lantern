// Package hlc implements a Hybrid Logical Clock (HLC) suitable for stamping
// mutations in Lantern's leaderless full-replica replication design.
//
// The construction follows Kulkarni, Demirbas, Madappa, Avva and Leone,
// "Logical Physical Clocks and Consistent Snapshots in Globally Distributed
// Databases" (2014). An HLC timestamp interleaves a wall-clock component
// (nanoseconds since the Unix epoch) with a logical counter that bumps when
// two events would otherwise collide on the same wall instant. Comparison is
// lexicographic over (wallNs, logical, nodeID), giving a total order without
// requiring synchronized clocks while staying close to physical time.
//
// This package is a leaf: it imports only the standard library. Wire encoding
// (proto round-trips) lives with the mutation message in pb/.
package hlc

import (
	"errors"
	"math"
	"sync"
	"time"
)

// DefaultMaxSkew is the default ceiling for the gap between a remote
// timestamp's wall component and local wall time. See replication RFC D3.
const DefaultMaxSkew = 500 * time.Millisecond

// ErrSkewExceeded is reported via [Clock.OnSkewExceeded] when an [Update]
// call observes a remote wall time more than MaxSkew ahead of local wall
// time. The remote timestamp is clamped, never rejected, so replication
// continues to make progress even when peers drift.
var ErrSkewExceeded = errors.New("hlc: remote wall time exceeds MaxSkew")

// ErrInvalidRestoreFloor means a persisted timestamp cannot safely seed a
// clock. RestoreFloor leaves the clock unchanged when it returns this error.
var ErrInvalidRestoreFloor = errors.New("hlc: invalid restore floor")

// NodeID identifies the origin of a timestamp. It is opaque to this package;
// callers typically derive it from a stable per-process UUID.
type NodeID [16]byte

// Timestamp is a Hybrid Logical Clock value.
//
// WallNs holds nanoseconds since the Unix epoch as observed at the origin
// clock at the moment the timestamp was produced. Logical is a counter that
// distinguishes events that share a WallNs. NodeID breaks the remaining ties
// so that two distinct origins can never produce equal timestamps.
type Timestamp struct {
	WallNs  int64
	Logical uint32
	NodeID  NodeID
}

// Less reports whether t orders strictly before other in the HLC total order.
func (t Timestamp) Less(other Timestamp) bool {
	if t.WallNs != other.WallNs {
		return t.WallNs < other.WallNs
	}
	if t.Logical != other.Logical {
		return t.Logical < other.Logical
	}
	for i := range t.NodeID {
		if t.NodeID[i] != other.NodeID[i] {
			return t.NodeID[i] < other.NodeID[i]
		}
	}
	return false
}

// Equal reports whether t and other are bit-identical.
func (t Timestamp) Equal(other Timestamp) bool {
	return t.WallNs == other.WallNs &&
		t.Logical == other.Logical &&
		t.NodeID == other.NodeID
}

// Clock is a thread-safe Hybrid Logical Clock for a single origin node.
//
// The zero value is not usable; construct with [New].
type Clock struct {
	nodeID NodeID

	// now returns current wall time in nanoseconds since the Unix epoch.
	// Tests inject a deterministic source via [Options.Now].
	now func() int64

	maxSkewNs      int64
	onSkewExceeded func(remote Timestamp, localWallNs int64, err error)

	mu      sync.Mutex
	wallNs  int64
	logical uint32
}

// Options configures a [Clock]. The zero value is valid: it uses the real
// monotonic wall clock, [DefaultMaxSkew], and a no-op skew callback.
type Options struct {
	// Now overrides the wall-time source. Useful for deterministic tests.
	// Must return nanoseconds since the Unix epoch.
	Now func() int64
	// MaxSkew bounds how far ahead of local wall time a remote stamp may be
	// before being clamped on Update. Zero means [DefaultMaxSkew].
	MaxSkew time.Duration
	// OnSkewExceeded is invoked, with the lock released, when Update clamps
	// a remote timestamp. Use it to emit a metric or log line.
	OnSkewExceeded func(remote Timestamp, localWallNs int64, err error)
}

// New constructs a Clock for the given origin node.
func New(nodeID NodeID, opts Options) *Clock {
	now := opts.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixNano() }
	}
	skew := opts.MaxSkew
	if skew <= 0 {
		skew = DefaultMaxSkew
	}
	cb := opts.OnSkewExceeded
	if cb == nil {
		cb = func(Timestamp, int64, error) {}
	}
	return &Clock{
		nodeID:         nodeID,
		now:            now,
		maxSkewNs:      skew.Nanoseconds(),
		onSkewExceeded: cb,
	}
}

// NodeID returns the origin identifier this clock stamps timestamps with.
func (c *Clock) NodeID() NodeID { return c.nodeID }

// RestoreFloor seeds the clock from a verified, committed timestamp. It does
// not apply the live-peer skew clamp: a backward wall-clock jump must not put
// new mutations below a timestamp that was already committed. The caller must
// validate the durable WAL/Snapshot cut before calling this method; an
// untrusted remote timestamp belongs in Update instead.
//
// RestoreFloor is safe to call concurrently with Now and Update. It never
// moves an already-used clock backward. A negative wall timestamp or the
// maximum representable wall/logical pair cannot provide a safe next stamp.
func (c *Clock) RestoreFloor(floor Timestamp) error {
	if err := validateRestoreFloor(floor); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.restoreFloorLocked(floor)
	return nil
}

func validateRestoreFloor(floor Timestamp) error {
	if floor.WallNs < 0 || (floor.WallNs == math.MaxInt64 && floor.Logical == math.MaxUint32) {
		return ErrInvalidRestoreFloor
	}
	return nil
}

func (c *Clock) restoreFloorLocked(floor Timestamp) {
	if floor.WallNs > c.wallNs || (floor.WallNs == c.wallNs && floor.Logical > c.logical) {
		c.wallNs = floor.WallNs
		c.logical = floor.Logical
	}
}

// RestoreFloorStage holds the Clock lock around a reversible in-place floor
// replacement. It lets a larger durable transaction perform every fallible
// validation before its WAL commit, then publish by only releasing locks.
// Commit and Abort are idempotent; callers must finish the stage exactly once.
type RestoreFloorStage struct {
	clock       *Clock
	previousW   int64
	previousL   uint32
	floor       Timestamp
	observeSkew func()
	terminated  bool
}

// BeginRestoreFloor stages max(current, floor) without changing the Clock
// object identity. Now, Update, and another restore wait until Commit or
// Abort. The returned Floor carries this Clock's NodeID and is safe to persist
// as the exact post-commit restart floor.
func (c *Clock) BeginRestoreFloor(floor Timestamp) (*RestoreFloorStage, error) {
	if err := validateRestoreFloor(floor); err != nil {
		return nil, err
	}
	c.mu.Lock()
	stage := &RestoreFloorStage{
		clock:     c,
		previousW: c.wallNs,
		previousL: c.logical,
	}
	c.restoreFloorLocked(floor)
	stage.floor = Timestamp{WallNs: c.wallNs, Logical: c.logical, NodeID: c.nodeID}
	return stage, nil
}

// BeginSnapshotCut stages a local Snapshot boundary using the same remote
// skew clamp as Update. A zero remote stamp advances only the local clock.
// Abort restores the initial state and suppresses the skew observation.
func (c *Clock) BeginSnapshotCut(remote Timestamp) *RestoreFloorStage {
	wall := c.now()
	c.mu.Lock()
	stage := &RestoreFloorStage{clock: c, previousW: c.wallNs, previousL: c.logical}
	if remote != (Timestamp{}) {
		if c.updateLocked(remote, wall) {
			stage.observeSkew = func() { c.onSkewExceeded(remote, wall, ErrSkewExceeded) }
		}
	}
	stage.floor = c.advanceLocked(wall)
	return stage
}

// Floor returns the exact staged local floor.
func (s *RestoreFloorStage) Floor() Timestamp {
	if s == nil {
		return Timestamp{}
	}
	return s.floor
}

// Commit publishes the staged floor by releasing the Clock lock.
func (s *RestoreFloorStage) Commit() {
	if s == nil || s.terminated {
		return
	}
	s.terminated = true
	s.clock.mu.Unlock()
	if s.observeSkew != nil {
		s.observeSkew()
	}
}

// Abort restores the prior wall/logical pair and releases the Clock lock.
func (s *RestoreFloorStage) Abort() {
	if s == nil || s.terminated {
		return
	}
	s.clock.wallNs = s.previousW
	s.clock.logical = s.previousL
	s.terminated = true
	s.clock.mu.Unlock()
}

// bumpLogical advances the clock past the current wall/logical pair. The
// representable HLC space is exhausted only at its absolute maximum; fail
// closed there instead of wrapping into an older timestamp.
func (c *Clock) bumpLogical() {
	if c.logical == math.MaxUint32 {
		if c.wallNs == math.MaxInt64 {
			panic("hlc: timestamp space exhausted")
		}
		c.wallNs++
		c.logical = 0
		return
	}
	c.logical++
}

// Now returns the next timestamp from this clock. The returned timestamp is
// strictly greater than every previously returned timestamp from the same
// clock and from any remote timestamp previously passed to [Clock.Update].
func (c *Clock) Now() Timestamp {
	wall := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.advanceLocked(wall)
}

func (c *Clock) advanceLocked(wall int64) Timestamp {
	if wall > c.wallNs {
		c.wallNs = wall
		c.logical = 0
	} else {
		c.bumpLogical()
	}
	return Timestamp{WallNs: c.wallNs, Logical: c.logical, NodeID: c.nodeID}
}

// Update integrates a timestamp received from a peer. The returned timestamp
// is strictly greater than the previous local state and the effective remote
// timestamp after any skew clamp, and the clock's internal state advances.
//
// If remote.WallNs is more than the configured MaxSkew ahead of local wall
// time, the wall component is clamped to localWall + MaxSkew and the
// configured OnSkewExceeded callback fires with [ErrSkewExceeded]. The
// remote timestamp is never rejected — replication keeps making progress
// even when peers drift, and operators observe the drift through the
// callback (typically wired to a counter).
func (c *Clock) Update(remote Timestamp) Timestamp {
	wall := c.now()
	c.mu.Lock()
	clamped := c.updateLocked(remote, wall)
	out := Timestamp{WallNs: c.wallNs, Logical: c.logical, NodeID: c.nodeID}
	c.mu.Unlock()
	if clamped {
		c.onSkewExceeded(remote, wall, ErrSkewExceeded)
	}
	return out
}

func (c *Clock) updateLocked(remote Timestamp, wall int64) bool {
	// Saturate the skew ceiling instead of overflowing near MaxInt64.
	ceiling := int64(math.MaxInt64)
	if wall <= math.MaxInt64-c.maxSkewNs {
		ceiling = wall + c.maxSkewNs
	}
	effectiveRemoteWall := remote.WallNs
	effectiveRemoteLogical := remote.Logical
	clamped := false
	if remote.WallNs > ceiling {
		effectiveRemoteWall = ceiling
		// The remote logical counter belongs to its rejected future wall
		// instant. Carrying it into the clamped instant can push the
		// result past the skew ceiling when that counter is exhausted.
		effectiveRemoteLogical = 0
		clamped = true
	}

	maxWall := wall
	if effectiveRemoteWall > maxWall {
		maxWall = effectiveRemoteWall
	}
	if c.wallNs > maxWall {
		maxWall = c.wallNs
	}

	switch {
	case maxWall == c.wallNs && maxWall == effectiveRemoteWall:
		// Both local state and remote are at the same wall instant. The
		// logical counter must exceed both contributing counters.
		if effectiveRemoteLogical > c.logical {
			c.logical = effectiveRemoteLogical
		}
		c.bumpLogical()
	case maxWall == c.wallNs:
		// Local state already at the leading wall instant.
		c.bumpLogical()
	case maxWall == effectiveRemoteWall:
		// Remote (possibly clamped) leads.
		c.wallNs = maxWall
		c.logical = effectiveRemoteLogical
		c.bumpLogical()
	default:
		// Physical wall time has moved past both prior states.
		c.wallNs = maxWall
		c.logical = 0
	}

	return clamped
}
