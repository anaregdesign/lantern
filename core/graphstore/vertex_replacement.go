package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"iter"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

const (
	maxSnapshotVertexDescriptorChanges  = 512
	maxSnapshotVertexDescriptorKeyBytes = 4 << 20
)

// GraphVertexReplacement proves the existing live Vertex descriptors can be
// kept, with bounded deadline updates and isolated membership changes.
type GraphVertexReplacement[K comparable] struct {
	expirations               []cache.ColdExpirationChange[K]
	insertions                []SnapshotVertexInsertion[K]
	removals                  []SnapshotVertexRemoval[K]
	onlyPermanentReplacements bool
}

// SnapshotVertexInsertion carries the cold membership needed after selection.
// The payload and HLC stay owned by the selected generation.
type SnapshotVertexInsertion[K comparable] struct {
	Key        K
	Expiration time.Time
	Clocked    bool
}

// SnapshotVertexRemoval carries the predecessor descriptor and an optional
// committed Delete tombstone that replaces the removed causal identity.
type SnapshotVertexRemoval[K comparable] struct {
	Key        K
	Expiration time.Time
	Clocked    bool
	Tombstone  Floor
}

// ExpirationChanges returns nil when the current deadlines can be kept.
func (r *GraphVertexReplacement[K]) ExpirationChanges() iter.Seq[cache.ColdExpirationChange[K]] {
	if len(r.expirations) == 0 {
		return nil
	}
	return slices.Values(r.expirations)
}

// VertexInsertions returns nil when no new descriptor is needed.
func (r *GraphVertexReplacement[K]) VertexInsertions() iter.Seq[SnapshotVertexInsertion[K]] {
	if len(r.insertions) == 0 {
		return nil
	}
	return slices.Values(r.insertions)
}

// VertexRemovals returns nil when no existing descriptor can be detached.
func (r *GraphVertexReplacement[K]) VertexRemovals() iter.Seq[SnapshotVertexRemoval[K]] {
	if len(r.removals) == 0 {
		return nil
	}
	return slices.Values(r.removals)
}

// ChangesVertexMembership reports whether an isolated descriptor is added or removed.
func (r *GraphVertexReplacement[K]) ChangesVertexMembership() bool {
	return len(r.insertions)+len(r.removals) != 0
}

// OnlyPermanentPayloadReplacements reports whether the exact cut changed only
// existing permanent Vertex payloads or HLCs, preserving clock membership.
// Finite rows and all non-Vertex records must be byte-identical.
func (r *GraphVertexReplacement[K]) OnlyPermanentPayloadReplacements() bool {
	return r != nil && r.onlyPermanentReplacements
}

// CompareGraphVertexReplacementShape compares cuts borrowed from InspectBase.
// The caller must supply a verified hidden graph normalized at the application
// time. Shared Vertices must preserve liveness and clock membership. Added or
// removed identities must be live on their respective cuts, isolated and free
// of prior Vertex floors. A removal may supply its exact live Delete tombstone
// and matching deadline projection row. Both cuts verify their projections,
// and all other non-Vertex records must stay exact. A nil plan leaves normal
// recovery available.
func (r *Rows[K, V]) CompareGraphVertexReplacementShape(ctx context.Context, active, staged GenerationRows, at time.Time) (*GraphVertexReplacement[K], error) {
	return r.compareGraphVertexReplacementShape(ctx, active, staged, at, nil)
}

// CompareGraphVertexReplacementWithSourceAppends also admits the same bounded
// live Source pairs as CompareGraphSourceAppends. The caller must own
// protected Edge provenance and certify the active projection independently.
func (r *Rows[K, V]) CompareGraphVertexReplacementWithSourceAppends(
	ctx context.Context, active, staged GenerationRows, at time.Time,
) (map[EdgeKey[K]]int, *GraphVertexReplacement[K], error) {
	// The comparison checks cut validity before the insertion proof uses ID.
	if staged.generationCut == nil {
		return nil, nil, ctx.Err()
	}
	var plan *GraphVertexReplacement[K]
	counts, matched, err := r.compareWithGraphSourceAppends(staged.ID(), at, nil, func(inserts *GraphSourceInsertions) (bool, error) {
		var err error
		plan, err = r.compareGraphVertexReplacementShape(ctx, active, staged, at, inserts)
		return plan != nil, err
	})
	if !matched || err != nil {
		return nil, nil, err
	}
	return counts, plan, nil
}

func (r *Rows[K, V]) compareGraphVertexReplacementShape(
	ctx context.Context, active, staged GenerationRows, at time.Time, inserts *GraphSourceInsertions,
) (*GraphVertexReplacement[K], error) {
	comparison, err := r.planGraphVertexReplacement(ctx, active, staged, at, nil)
	if err != nil || comparison == nil {
		return nil, err
	}
	matched, err := compareGraphRecords(ctx, staged.nonVertexGraphRecords(ctx, comparison.removalFloors), active.nonVertexGraphRecords(ctx, nil), inserts, false)
	if !matched || err != nil {
		return nil, err
	}
	plan := &comparison.plan
	plan.onlyPermanentReplacements = inserts == nil && comparison.replacedPermanent && !comparison.replacedFinite &&
		len(plan.expirations) == 0 && !plan.ChangesVertexMembership()
	return plan, nil
}

// SnapshotGraphEdits holds the complete descriptor changes proved from one
// paired active and hidden Snapshot. The serving owner must keep the same
// reservation and independently certify its applied Graph projection.
type SnapshotGraphEdits[K comparable] struct {
	Vertices   *GraphVertexReplacement[K]
	Insertions *SnapshotEdgeInsertions[K]
	Resets     *SnapshotEdgeResets[K]
	Removal    *SnapshotEdgeRemoval[K]
	Appends    map[EdgeKey[K]]int
}

// CompareSnapshotGraphEdits admits bounded existing Source edits and isolated
// Vertex descriptor edits. New protected Add-only buckets may coexist with
// isolated live Vertex insertions or replacements that leave their endpoints
// unchanged. A whole Edge removal must be the only change. The caller
// verifies sealed native Edge provenance.
func (r *Rows[K, V]) CompareSnapshotGraphEdits(
	ctx context.Context, active, staged GenerationRows, at time.Time,
) (*SnapshotGraphEdits[K], error) {
	oldStats, newStats, found, err := snapshotGraphEditTopology(ctx, active, staged, at)
	if err != nil || !found {
		return nil, err
	}
	if oldStats == newStats {
		counts, vertices, resets, err := r.CompareGraphVertexReplacementWithSourceAppendsAndResets(ctx, active, staged, at)
		if err != nil || vertices == nil {
			return nil, err
		}
		return &SnapshotGraphEdits[K]{Vertices: vertices, Resets: resets, Appends: counts}, nil
	}
	if newStats.Edges < oldStats.Edges {
		removal, err := r.compareSnapshotEdgeRemoval(ctx, active, staged, at, oldStats, newStats)
		if err != nil || removal == nil {
			return nil, err
		}
		return &SnapshotGraphEdits[K]{Removal: removal}, nil
	}
	return r.compareSnapshotGraphInsertions(ctx, active, staged, at, oldStats, newStats)
}

// CompareSnapshotGraphInsertions only considers the new-bucket part of the
// Snapshot edit plan. The caller must match its Sources to the accepted replay.
// A changed Edge count rules out a pure Vertex replacement even if no plan fits.
func (r *Rows[K, V]) CompareSnapshotGraphInsertions(
	ctx context.Context, active, staged GenerationRows, at time.Time,
) (plan *SnapshotGraphEdits[K], edgeCountChanged bool, err error) {
	oldStats, newStats, found, err := snapshotGraphEditTopology(ctx, active, staged, at)
	if err != nil || !found || oldStats.Edges == newStats.Edges {
		return nil, false, err
	}
	plan, err = r.compareSnapshotGraphInsertions(ctx, active, staged, at, oldStats, newStats)
	return plan, true, err
}

func snapshotGraphEditTopology(ctx context.Context, active, staged GenerationRows, at time.Time) (oldStats, newStats TopologyStats, found bool, err error) {
	if at.IsZero() || !snapshotResetCutsMatch(active, staged) {
		return oldStats, newStats, false, ctx.Err()
	}
	oldStats, found, err = topology.ReadStats(active.snapshot, active.generation)
	if err != nil || !found {
		return oldStats, newStats, found, err
	}
	newStats, found, err = topology.ReadStats(staged.snapshot, staged.generation)
	return oldStats, newStats, found, err
}

func (r *Rows[K, V]) compareSnapshotGraphInsertions(
	ctx context.Context, active, staged GenerationRows, at time.Time, oldStats, newStats TopologyStats,
) (*SnapshotGraphEdits[K], error) {
	if newStats.Edges <= oldStats.Edges || newStats.Edges-oldStats.Edges > MaxSnapshotSourceAppends {
		return nil, ctx.Err()
	}
	var edits snapshotVertexEdits
	vertices, err := r.planGraphVertexReplacement(ctx, active, staged, at, &edits)
	if err != nil || vertices == nil || len(vertices.plan.removals) != 0 || edits.exceeded {
		return nil, err
	}
	isolated, err := edits.isolated(ctx, active, staged)
	if err != nil || !isolated {
		return nil, err
	}
	budget := snapshotSourceProofBudget{count: len(edits.keys), keyBytes: edits.bytes}
	insertions, err := r.compareSnapshotEdgeInsertionRecords(ctx, active, staged, at, oldStats, newStats,
		active.nonVertexGraphRecords(ctx, nil), staged.nonVertexGraphRecords(ctx, nil), &budget)
	if err != nil || insertions == nil {
		return nil, err
	}
	result := &SnapshotGraphEdits[K]{Insertions: insertions, Appends: insertions.ExistingSourceAppends()}
	if len(edits.keys) != 0 {
		result.Vertices = &vertices.plan
	}
	return result, nil
}

// CompareGraphVertexReplacementWithSourceAppendsAndResets admits the same
// Vertex and Source append shapes, plus bounded isolated live Vertex
// replacements or insertions together with protected existing Edge Resets.
// The caller must own separately verified sealed native input.
func (r *Rows[K, V]) CompareGraphVertexReplacementWithSourceAppendsAndResets(
	ctx context.Context, active, staged GenerationRows, at time.Time,
) (map[EdgeKey[K]]int, *GraphVertexReplacement[K], *SnapshotEdgeResets[K], error) {
	var mixed snapshotVertexEdits
	comparison, err := r.planGraphVertexReplacement(ctx, active, staged, at, &mixed)
	if err != nil || comparison == nil {
		return nil, nil, nil, err
	}
	stagedRecords, activeRecords := staged.nonVertexGraphRecords(ctx, comparison.removalFloors), active.nonVertexGraphRecords(ctx, nil)
	counts, matched, candidate, err := r.compareSnapshotResetCandidate(ctx, stagedRecords, activeRecords, staged.generation, at)
	if matched {
		return counts, &comparison.plan, nil, err
	}
	if err != nil || !candidate || len(comparison.plan.removals) != 0 || len(mixed.keys) == 0 {
		return nil, nil, nil, err
	}
	isolated, err := mixed.isolated(ctx, active, staged)
	if err != nil || !isolated {
		return nil, nil, nil, err
	}
	counts, resets, err := r.compareSnapshotEdgeResetRecords(ctx, active, staged, activeRecords, stagedRecords, at)
	if err != nil || resets == nil {
		return nil, nil, nil, err
	}
	return counts, &comparison.plan, resets, nil
}

type snapshotVertexEdits struct {
	keys     [][]byte
	bytes    int
	exceeded bool
}

func (d *snapshotVertexEdits) add(key []byte) {
	if d == nil || d.exceeded {
		return
	}
	if len(d.keys) == maxSnapshotVertexDescriptorChanges || len(key) > maxSnapshotVertexDescriptorKeyBytes-d.bytes {
		d.exceeded = true
		d.keys = nil
		return
	}
	d.keys = append(d.keys, bytes.Clone(key))
	d.bytes += len(key)
}

func (d *snapshotVertexEdits) isolated(ctx context.Context, active, staged GenerationRows) (bool, error) {
	for _, key := range d.keys {
		isolated, err := active.isolatedVertex(ctx, key)
		if err != nil || !isolated {
			return false, err
		}
		isolated, err = staged.isolatedVertex(ctx, key)
		if err != nil || !isolated {
			return false, err
		}
	}
	return true, ctx.Err()
}

type graphVertexReplacementComparison[K comparable] struct {
	plan              GraphVertexReplacement[K]
	removalFloors     map[string]struct{}
	replacedPermanent bool
	replacedFinite    bool
}

func (r *Rows[K, V]) planGraphVertexReplacement(
	ctx context.Context, active, staged GenerationRows, at time.Time, mixed *snapshotVertexEdits,
) (*graphVertexReplacementComparison[K], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if at.IsZero() || !snapshotResetCutsMatch(active, staged) {
		return nil, nil
	}
	stagedDeadlines, err := vertexDeadlineReady(ctx, staged.snapshot, staged.generation)
	if err != nil {
		return nil, err
	}
	var comparison graphVertexReplacementComparison[K]
	plan := &comparison.plan
	var removalFloors map[string]struct{}
	var keyBytes int
	reserve := func(encodedKey []byte) bool {
		if len(plan.expirations)+len(plan.insertions)+len(plan.removals) == maxSnapshotVertexDescriptorChanges ||
			len(encodedKey) > maxSnapshotVertexDescriptorKeyBytes-keyBytes {
			return false
		}
		keyBytes += len(encodedKey)
		return true
	}
	pairs := func(cut GenerationRows) iter.Seq2[vertexRecordPair[K], error] {
		return r.vertexPairsInBounds(ctx, cut.snapshot, cut.generation, false, nil, verifiedVertexBounds(ctx, cut.snapshot, cut.generation), nil)
	}
	next, stop := iter.Pull2(pairs(active))
	defer stop()
	old, err, more := next()
	if err != nil {
		return nil, err
	}
	remove := func() (bool, error) {
		before := old.header.Metadata
		if !cache.IsLiveAt(before.Expiration, at) || !reserve(old.encodedKey()) {
			return false, ctx.Err()
		}
		isolated, err := active.isolatedVertex(ctx, old.encodedKey())
		if err != nil || !isolated {
			return false, err
		}
		floorKey := FloorKey[K]{Kind: VertexTombstone, Key: old.key}
		tombstone, found, err := r.GetFloor(staged.snapshot, staged.generation, floorKey)
		if err != nil {
			return false, err
		}
		if found {
			if !cache.IsLiveAt(tombstone.Expiration, at) || tombstone.HLC.Less(before.HLC) {
				return false, ctx.Err()
			}
			rawKey, err := r.floorKey(staged.generation, floorKey)
			if err != nil {
				return false, err
			}
			cost := len(rawKey)
			if stagedDeadlines {
				cost += len(rawKey) + vertexDeadlineTimeBytes
			}
			if cost > maxSnapshotVertexDescriptorKeyBytes-keyBytes {
				return false, ctx.Err()
			}
			keyBytes += cost
			if removalFloors == nil {
				removalFloors = make(map[string]struct{})
			}
			removalFloors[string(rawKey)] = struct{}{}
			if stagedDeadlines {
				// The exact companion is eligible only after both cuts pass
				// projection verification below.
				projectionKey, err := vertexDeadlineKey(staged.generation, rawKey, tombstone.Expiration)
				if err != nil {
					return false, err
				}
				removalFloors[string(projectionKey)] = struct{}{}
			}
		}
		if _, err := old.read(ctx, active.snapshot); err != nil {
			return false, err
		}
		plan.removals = append(plan.removals, SnapshotVertexRemoval[K]{
			Key: old.key, Expiration: before.Expiration, Clocked: before.HLC != (hlc.Timestamp{}), Tombstone: tombstone,
		})
		old, err, more = next()
		return err == nil, err
	}
	for replacement, err := range pairs(staged) {
		if err != nil {
			return nil, err
		}
		after := replacement.header.Metadata
		if !cache.IsLiveAt(after.Expiration, at) {
			return nil, ctx.Err()
		}
		for more && bytes.Compare(old.encodedKey(), replacement.encodedKey()) < 0 {
			if ok, err := remove(); !ok {
				return nil, err
			}
		}
		if !more || !bytes.Equal(replacement.encodedKey(), old.encodedKey()) {
			if !reserve(replacement.encodedKey()) {
				return nil, ctx.Err()
			}
			key, err := r.encodeKey(replacement.key)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(rowcodec.AppendKeyString(nil, key), replacement.encodedKey()) {
				return nil, ErrInvalidRow
			}
			isolated, err := staged.isolatedVertex(ctx, replacement.encodedKey())
			if err != nil || !isolated {
				return nil, err
			}
			value, err := replacement.read(ctx, staged.snapshot)
			if err != nil {
				return nil, err
			}
			if _, err := r.decodeVertexValue(replacement.key, after.Expiration, value.Value); err != nil {
				return nil, err
			}
			mixed.add(replacement.encodedKey())
			plan.insertions = append(plan.insertions, SnapshotVertexInsertion[K]{
				Key: replacement.key, Expiration: after.Expiration, Clocked: after.HLC != (hlc.Timestamp{}),
			})
			continue
		}
		before := old.header.Metadata
		if !cache.IsLiveAt(before.Expiration, at) || (before.HLC == (hlc.Timestamp{})) != (after.HLC == (hlc.Timestamp{})) {
			return nil, ctx.Err()
		}
		expirationChanged := !before.Expiration.Equal(after.Expiration)
		if expirationChanged {
			if !reserve(replacement.encodedKey()) {
				return nil, ctx.Err()
			}
			plan.expirations = append(plan.expirations, cache.ColdExpirationChange[K]{
				Key: replacement.key, Before: before.Expiration, After: after.Expiration,
			})
		}
		value, valueChanged, err := compareVertexPairAttachments(ctx, staged.snapshot, old, replacement)
		if err != nil {
			return nil, err
		}
		if expirationChanged || valueChanged || before.HLC != after.HLC {
			mixed.add(replacement.encodedKey())
			if before.Expiration.IsZero() && after.Expiration.IsZero() {
				comparison.replacedPermanent = true
			} else {
				comparison.replacedFinite = true
			}
		}
		if expirationChanged || valueChanged {
			if _, err := r.decodeVertexValue(replacement.key, after.Expiration, value); err != nil {
				return nil, err
			}
		}
		old, err, more = next()
		if err != nil {
			return nil, err
		}
	}
	for more {
		if ok, err := remove(); !ok {
			return nil, err
		}
	}
	if err := verifyVertexDeadlines(ctx, active.snapshot, active.generation, active.hidden); err != nil {
		return nil, err
	}
	if err := verifyVertexDeadlines(ctx, staged.snapshot, staged.generation, staged.hidden); err != nil {
		return nil, err
	}
	comparison.removalFloors = removalFloors
	return &comparison, nil
}

// Only the selected bytes survive the exact comparison, not the predecessor
// alongside them during application decoding or the next ordered step.
func compareVertexPairAttachments[K comparable](ctx context.Context, snap *tarp.Snapshot, before, after vertexRecordPair[K]) ([]byte, bool, error) {
	previous, err := before.read(ctx, snap)
	if err != nil {
		return nil, false, err
	}
	selected, err := after.read(ctx, snap)
	if err != nil {
		return nil, false, err
	}
	return selected.Value, !bytes.Equal(previous.Value, selected.Value), nil
}

// Check physical adjacency in both directions, including dangling and empty
// Edges. The complete non-Vertex comparison extends the staged absence proof
// to the predecessor. A topology row or a retained Vertex floor also owns
// state that this insertion plan cannot change.
func (v GenerationRows) isolatedVertex(ctx context.Context, encodedKey []byte) (bool, error) {
	for _, family := range [...]byte{rowcodec.EdgeFamily, rowcodec.IncomingEdgeFamily, rowcodec.TopologyFamily, byte(VertexBarrier), byte(VertexTombstone)} {
		prefix := binary.BigEndian.AppendUint64([]byte{rowcodec.GraphDomain}, v.generation)
		prefix = append(append(prefix, family), encodedKey...)
		lower, upper := tarp.PrefixRange(prefix)
		for _, err := range v.snapshot.KeysRange(ctx, lower, upper) {
			return false, err
		}
	}
	return true, ctx.Err()
}

// The Vertex and metadata ranges were already verified as pairs. Visit the
// remaining ranges in one key order, including Source primary and order
// families on opposite sides of the Vertex metadata.
func (v GenerationRows) nonVertexGraphRecords(ctx context.Context, removalFloors map[string]struct{}) iter.Seq2[tarp.Entry, error] {
	return v.snapshotGraphRecords(ctx, func(yield func(tarp.Entry, error) bool) {
		for _, bounds := range v.nonVertexGraphBounds() {
			for row, err := range v.logicalGraphRange(ctx, bounds, false) {
				if err == nil && len(removalFloors) != 0 {
					if _, matched := removalFloors[string(row.Key)]; matched {
						continue
					}
				}
				if !yield(row, err) || err != nil {
					return
				}
			}
		}
	}, nil)
}

func (v GenerationRows) nonVertexGraphBounds() [2]scanBounds {
	prefix := binary.BigEndian.AppendUint64([]byte{rowcodec.GraphDomain}, v.generation)
	family := func(id byte) []byte { return append(append([]byte(nil), prefix...), id) }
	return [2]scanBounds{
		{family(rowcodec.EdgeFamily), family(rowcodec.VertexMetadataFamily)},
		{family(rowcodec.IncomingEdgeFamily), prefixBounds(prefix).upper},
	}
}
