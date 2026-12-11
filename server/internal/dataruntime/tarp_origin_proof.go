package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"math/bits"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

const (
	tarpOriginProofFork   byte  = 27
	tarpOriginBits        uint8 = 8 * uint8(len(hlc.NodeID{}))
	tarpOriginProofRefLen       = 1 + len(hlc.NodeID{}) + sha256.Size
	tarpOriginForkBytes         = 2 * tarpOriginProofRefLen
)

var (
	errInvalidTarpOriginProof   = errors.New("invalid Tarp Origin proof")
	errInvalidTarpOriginPrimary = errors.New("invalid Tarp Origin primary")
)

// A compressed binary prefix tree commits to the canonical Origin bytes.
// Leaves are the existing primary rows. Persist only forks, by normalized
// prefix, so advancing an Origin overwrites its path without orphan rows.
type tarpOriginProofRef struct {
	prefix hlc.NodeID
	digest [sha256.Size]byte
	bits   uint8
}

func (r tarpOriginProofRef) empty() bool { return r == (tarpOriginProofRef{}) }

func (r tarpOriginProofRef) appendTo(dst []byte) []byte {
	dst = append(dst, r.bits)
	dst = append(dst, r.prefix[:]...)
	return append(dst, r.digest[:]...)
}

func decodeTarpOriginProofRef(raw []byte) (tarpOriginProofRef, error) {
	if len(raw) != tarpOriginProofRefLen {
		return tarpOriginProofRef{}, errInvalidTarpOriginProof
	}
	ref := tarpOriginProofRef{bits: raw[0], prefix: hlc.NodeID(raw[1:17]), digest: [sha256.Size]byte(raw[17:])}
	if ref.empty() {
		return ref, nil
	}
	if ref.bits > tarpOriginBits || ref.digest == ([sha256.Size]byte{}) ||
		ref.prefix != tarpOriginPrefix(ref.prefix, ref.bits) ||
		ref.bits == tarpOriginBits && ref.prefix == (hlc.NodeID{}) {
		return tarpOriginProofRef{}, errInvalidTarpOriginProof
	}
	return ref, nil
}

func tarpOriginPrefix(id hlc.NodeID, length uint8) hlc.NodeID {
	if length < tarpOriginBits {
		last, tail := length/8, length%8
		id[last] &= ^byte(0) << (8 - tail)
		clear(id[last+1:])
	}
	return id
}

func tarpOriginSharedBits(a, b hlc.NodeID) uint8 {
	for i := range a {
		if delta := a[i] ^ b[i]; delta != 0 {
			return uint8(i*8 + bits.LeadingZeros8(delta))
		}
	}
	return tarpOriginBits
}

func tarpOriginBit(id hlc.NodeID, index uint8) uint8 { return (id[index/8] >> (7 - index%8)) & 1 }

func tarpOriginLeaf(id hlc.NodeID, raw []byte) tarpOriginProofRef {
	var body [1 + len(id) + tarpOriginValueBytes]byte
	body[0] = 0
	copy(body[1:], id[:])
	copy(body[1+len(id):], raw)
	return tarpOriginProofRef{prefix: id, bits: tarpOriginBits, digest: sha256.Sum256(body[:])}
}

type tarpOriginFork struct {
	ref      tarpOriginProofRef
	children [2]tarpOriginProofRef
}

func (n tarpOriginFork) bytes() []byte {
	raw := make([]byte, 0, tarpOriginForkBytes)
	for _, child := range n.children {
		raw = child.appendTo(raw)
	}
	return raw
}

func tarpOriginForkDigest(ref tarpOriginProofRef, raw []byte) [sha256.Size]byte {
	var body [2 + len(hlc.NodeID{}) + tarpOriginForkBytes]byte
	body[0], body[1] = 1, ref.bits
	copy(body[2:], ref.prefix[:])
	copy(body[2+len(ref.prefix):], raw)
	return sha256.Sum256(body[:])
}

func newTarpOriginFork(left, right tarpOriginProofRef) tarpOriginFork {
	length := tarpOriginSharedBits(left.prefix, right.prefix)
	node := tarpOriginFork{
		ref:      tarpOriginProofRef{prefix: tarpOriginPrefix(left.prefix, length), bits: length},
		children: [2]tarpOriginProofRef{left, right},
	}
	node.ref.digest = tarpOriginForkDigest(node.ref, node.bytes())
	return node
}

func tarpOriginForkKey(gen uint64, ref tarpOriginProofRef) []byte {
	return append(append(tarpServiceKey(gen, tarpOriginProofFork), ref.bits), ref.prefix[:]...)
}

func readTarpOriginFork(ctx context.Context, snap *tarp.Snapshot, gen uint64, ref tarpOriginProofRef) (tarpOriginFork, error) {
	raw, err := tarpstorage.GraphRecords.Read(ctx, snap, tarpOriginForkKey(gen, ref), func(width int64) error {
		if width != int64(tarpOriginForkBytes) {
			return errInvalidTarpOriginProof
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) || err == nil && tarpOriginForkDigest(ref, raw) != ref.digest {
		return tarpOriginFork{}, errInvalidTarpOriginProof
	}
	if err != nil {
		return tarpOriginFork{}, err
	}
	node := tarpOriginFork{ref: ref}
	for i := range node.children {
		child, err := decodeTarpOriginProofRef(raw[i*tarpOriginProofRefLen : (i+1)*tarpOriginProofRefLen])
		if err != nil || child.empty() || child.bits <= ref.bits ||
			tarpOriginSharedBits(child.prefix, ref.prefix) < ref.bits || tarpOriginBit(child.prefix, ref.bits) != uint8(i) {
			return tarpOriginFork{}, errInvalidTarpOriginProof
		}
		node.children[i] = child
	}
	return node, nil
}

type tarpOriginProofPath struct {
	terminal tarpOriginProofRef
	forks    []tarpOriginFork
}

// traceTarpOriginProof requires an independently accepted root. Every fork
// is checked before it supplies the next reference. A divergent prefix
// proves nonmembership only if the exact primary row is also absent.
func traceTarpOriginProof(ctx context.Context, snap *tarp.Snapshot, gen uint64, root tarpOriginProofRef, id hlc.NodeID) (OriginState, tarpOriginProofPath, error) {
	var path tarpOriginProofPath
	row, err := readTarpOriginProof(ctx, snap, gen, root, id, &path)
	return row, path, err
}

func readTarpOriginProof(
	ctx context.Context, snap *tarp.Snapshot, gen uint64, root tarpOriginProofRef, id hlc.NodeID, path *tarpOriginProofPath,
) (OriginState, error) {
	terminal := root
	for !terminal.empty() && terminal.bits < tarpOriginBits &&
		tarpOriginSharedBits(id, terminal.prefix) >= terminal.bits {
		fork, err := readTarpOriginFork(ctx, snap, gen, terminal)
		if err != nil {
			return OriginState{}, err
		}
		if path != nil {
			path.forks = append(path.forks, fork)
		}
		terminal = fork.children[tarpOriginBit(id, fork.ref.bits)]
	}
	if path != nil {
		path.terminal = terminal
	}
	key := tarpOriginKey(gen, id)
	if terminal.bits != tarpOriginBits || terminal.prefix != id {
		for _, err := range tarpstorage.GraphRecords.Keys(ctx, snap, key, append(key, 0), nil) {
			if err != nil {
				return OriginState{}, err
			}
			return OriginState{}, errInvalidTarpOriginProof
		}
		return OriginState{}, nil
	}
	raw, err := tarpstorage.GraphRecords.Read(ctx, snap, key, func(width int64) error {
		if width != int64(tarpOriginValueBytes) {
			return errInvalidTarpOriginProof
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) || err == nil && tarpOriginLeaf(id, raw) != terminal {
		return OriginState{}, errInvalidTarpOriginProof
	}
	if err != nil {
		return OriginState{}, err
	}
	row, err := readTarpOrigin(raw, id)
	if err != nil {
		return OriginState{}, fmt.Errorf("%w: %v", errInvalidTarpOriginProof, err)
	}
	return row, nil
}

// stage writes a previously verified path's new primary and forks in the
// same batch. The caller co-commits the returned root with the relay cut.
func (path tarpOriginProofPath) stage(w graphstore.Writer, gen uint64, id hlc.NodeID, raw []byte) tarpOriginProofRef {
	next := tarpOriginLeaf(id, raw)
	if last := path.terminal; !last.empty() && (last.bits != tarpOriginBits || last.prefix != id) {
		left, right := last, next
		if bytes.Compare(left.prefix[:], right.prefix[:]) > 0 {
			left, right = right, left
		}
		fork := newTarpOriginFork(left, right)
		w.Put(tarpOriginForkKey(gen, fork.ref), fork.bytes())
		next = fork.ref
	}
	for i := len(path.forks) - 1; i >= 0; i-- {
		fork := path.forks[i]
		fork.children[tarpOriginBit(id, fork.ref.bits)] = next
		encoded := fork.bytes()
		w.Put(tarpOriginForkKey(gen, fork.ref), encoded)
		fork.ref.digest = tarpOriginForkDigest(fork.ref, encoded)
		next = fork.ref
	}
	w.Put(tarpOriginKey(gen, id), raw)
	return next
}

type tarpOriginOpenFork struct {
	left tarpOriginProofRef
	bits uint8
}

// Ordered input closes completed subtrees immediately. Unfinished forks are
// only the path to the last leaf, bounded by the width of one NodeID.
type tarpOriginProofBuilder struct {
	stack [tarpOriginBits]tarpOriginOpenFork
	depth int
	last  hlc.NodeID
	right tarpOriginProofRef
	emit  func(tarpOriginFork) error
}

func (b *tarpOriginProofBuilder) add(id hlc.NodeID, raw []byte) error {
	if !b.right.empty() {
		if bytes.Compare(b.last[:], id[:]) >= 0 {
			return fmt.Errorf("%w: unordered primary Origins", errInvalidTarpOriginProof)
		}
		split := tarpOriginSharedBits(b.last, id)
		if err := b.closeThrough(split); err != nil {
			return err
		}
		b.stack[b.depth] = tarpOriginOpenFork{left: b.right, bits: split}
		b.depth++
	}
	b.right = tarpOriginLeaf(id, raw)
	b.last = id
	return nil
}

func (b *tarpOriginProofBuilder) closeThrough(minimum uint8) error {
	for b.depth != 0 && b.stack[b.depth-1].bits >= minimum {
		b.depth--
		fork := newTarpOriginFork(b.stack[b.depth].left, b.right)
		if b.emit != nil {
			if err := b.emit(fork); err != nil {
				return err
			}
		}
		b.right = fork.ref
	}
	return nil
}

func (b *tarpOriginProofBuilder) finish() (tarpOriginProofRef, error) {
	err := b.closeThrough(0)
	return b.right, err
}

func verifyTarpOriginProofBuilder(ctx context.Context, snap *tarp.Snapshot, gen uint64) *tarpOriginProofBuilder {
	return &tarpOriginProofBuilder{emit: func(node tarpOriginFork) error {
		_, err := readTarpOriginFork(ctx, snap, gen, node.ref)
		return err
	}}
}

type tarpOriginPrimary struct {
	state OriginState
	raw   []byte
}

func scanTarpOriginPrimaries(ctx context.Context, snap *tarp.Snapshot, gen uint64, after hlc.NodeID) iter.Seq2[tarpOriginPrimary, error] {
	lower, upper := tarp.PrefixRange(tarpServiceKey(gen, tarpRelayOrigin))
	prefixLen := len(lower)
	if after != (hlc.NodeID{}) {
		lower = append(tarpOriginKey(gen, after), 0)
	}
	keys := tarpstorage.GraphRecords.Keys(ctx, snap, lower, upper, func(width int) error {
		if width != prefixLen+len(hlc.NodeID{}) {
			return fmt.Errorf("%w: invalid Tarp origin key", errInvalidTarpOriginPrimary)
		}
		return nil
	})
	return func(yield func(tarpOriginPrimary, error) bool) {
		for key, err := range keys {
			if err != nil {
				yield(tarpOriginPrimary{}, err)
				return
			}
			id := hlc.NodeID(key[prefixLen:])
			data, err := tarpstorage.GraphRecords.Verify(ctx, snap, key, admitTarpOriginPrimaryWidth)
			if err != nil {
				yield(tarpOriginPrimary{}, err)
				return
			}
			row, err := readTarpOrigin(data, id)
			if err != nil {
				yield(tarpOriginPrimary{}, fmt.Errorf("%w: %v", errInvalidTarpOriginPrimary, err))
				return
			}
			if !yield(tarpOriginPrimary{state: row, raw: data}, nil) {
				return
			}
		}
	}
}

func admitTarpOriginPrimaryWidth(width int64) error {
	if width != int64(tarpOriginValueBytes) {
		return fmt.Errorf("%w: invalid persisted origin position (value width)", errInvalidTarpOriginPrimary)
	}
	return nil
}

// Recompute the canonical proof from the exact persisted primary rows and
// check the corresponding forks. Ordering and depth bound the verifier's
// workspace, including when this cut has no retained relay suffix.
func verifyTarpOriginCut(ctx context.Context, snap *tarp.Snapshot, gen uint64, cut tarpRelayCut, visit func(OriginState)) error {
	proof := verifyTarpOriginProofBuilder(ctx, snap, gen)
	var count uint64
	for primary, err := range scanTarpOriginPrimaries(ctx, snap, gen, hlc.NodeID{}) {
		if err != nil {
			return err
		}
		state := primary.state
		if cut.receipts && state.LastHLC.NodeID != state.Origin {
			return errors.New("stored receipt origin HLC identity mismatch")
		}
		if err := proof.add(state.Origin, primary.raw); err != nil {
			return err
		}
		count++
		if visit != nil {
			visit(state)
		}
	}
	root, err := proof.finish()
	if err != nil {
		return err
	}
	if count != cut.origins || root != cut.originProof {
		return errInvalidTarpOriginProof
	}
	return ctx.Err()
}

type tarpSealedOrigins struct {
	rows            graphstore.GenerationServiceSeal
	count, localSeq uint64
	root            tarpOriginProofRef
	receipts        bool
	recovery        *originRecoveryImage
	delta           []OriginState
	reuse           tarpOriginRecoveryReuse
	volume          *scratch.VolumeBudget
	overlap         *tarpOriginRecovery
}

func (s tarpSealedOrigins) matches(target *graphstore.Generation, generation uint64, cut tarpRelayCut) bool {
	return s.count == cut.origins && s.root == cut.originProof && s.receipts == cut.receipts &&
		s.rows.Matches(target, generation, tarpRelayOrigin, tarpOriginProofFork)
}

func (s *tarpSealedOrigins) closeRecovery() {
	if s.overlap != nil {
		s.overlap.finishSnapshotRecovery()
		s.overlap = nil
	} else if s.recovery != nil {
		_ = s.recovery.close()
	}
	s.recovery, s.delta = nil, nil
}

func (s *tarpSealedOrigins) checkRecovery(ctx context.Context, relay *tarpRelay, target *graphstore.Generation) error {
	if s.reuse.base != nil {
		if err := relay.recoveryOrigins.checkReuse(s.reuse, relay.acknowledgedOrigins.Load()); err == nil {
			return nil
		}
		// A change to the independent image can disqualify reuse without
		// invalidating the sealed rows. Recover from those rows before selection.
		cut := tarpRelayCut{origins: s.count, originProof: s.root, receipts: s.receipts}
		if err := target.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
			return s.verifyRecovery(ctx, active, staged, cut, relay, true)
		}); err != nil {
			s.closeRecovery()
			return err
		}
		s.reuse = tarpOriginRecoveryReuse{}
	}
	if s.recovery == nil {
		return errOriginRecoveryUnavailable
	}
	if s.delta != nil {
		if uint64(len(s.delta)) != s.count || cap(s.delta) != tarpOriginChunkRows {
			return errInvalidTarpOriginProof
		}
		return relay.recoveryOrigins.checkSnapshotDelta(s.recovery)
	}
	witness := s.recovery.witness
	if witness.count != s.count || witness.root != s.root {
		return errInvalidTarpOriginProof
	}
	return s.recovery.check(witness)
}

func (s *tarpSealedOrigins) publishRecovery(owner *tarpOriginRecovery, next tarpAcknowledgedOrigins) *originRecoveryImage {
	if s.recovery == nil {
		if s.reuse.base != nil {
			owner.rebind(s.reuse, next)
			s.reuse = tarpOriginRecoveryReuse{}
		}
		return nil
	}
	old, accepted := owner.replace(s.recovery, s.delta, next)
	if accepted {
		s.recovery, s.delta = nil, nil
	}
	return old
}

func (r *tarpRelay) sealStagedOrigins(ctx context.Context, target *graphstore.Generation, cut tarpRelayCut, repairingAccepted bool) (tarpSealedOrigins, error) {
	verified := tarpSealedOrigins{count: cut.origins, root: cut.originProof, receipts: cut.receipts}
	if r.requiresOriginRecovery() && !repairingAccepted {
		verified.volume = r.db.VolumeBudget()
	}
	seal, err := target.SealServiceRows(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		if r.requiresOriginRecovery() {
			prior := r.acknowledgedOrigins.Load()
			if prior != nil && prior.count == cut.origins && prior.root == cut.originProof {
				current, err := readTarpRelayCutContext(ctx, active.Snapshot, active.Generation, r.namespace, active.Database().NodeID())
				if err == nil && current.receipts == cut.receipts && current.originWitness() == prior.tarpOriginWitness {
					verified.reuse = r.recoveryOrigins.prepareReuse(ctx, prior)
				}
			}
		}
		return verified.verifyRecovery(ctx, active, staged, cut, r, verified.reuse.base == nil)
	}, tarpRelayOrigin, tarpOriginProofFork)
	if err != nil {
		verified.closeRecovery()
		return tarpSealedOrigins{}, err
	}
	verified.rows = seal
	return verified, nil
}

func (s *tarpSealedOrigins) verifyRecovery(ctx context.Context, active *graphstore.ReadView, staged graphstore.GenerationRows, cut tarpRelayCut, relay *tarpRelay, build bool) error {
	local := active.Database().NodeID()
	var localSeq uint64
	var base *originRecoveryImage
	var delta []OriginState
	var builder *originRecoveryImageBuilder
	var scratchErr error
	if build {
		owner := &relay.recoveryOrigins
		if relay.requiresOriginRecovery() {
			base, builder, scratchErr = owner.beginSnapshotRecovery(ctx, active.Database().Directory(), cut.originWitness(), s.volume)
			if scratchErr != nil {
				return fmt.Errorf("admit selected Origin recovery image: %w", originRecoveryReadError(scratchErr))
			}
			s.overlap = owner
			if base != nil {
				delta = make([]OriginState, 0, tarpOriginChunkRows)
			}
		} else {
			builder, scratchErr = owner.scratch.newBuilder(ctx, active.Database().Directory(), cut.originWitness())
			if builder != nil {
				defer builder.close()
			}
		}
	}
	err := verifyTarpOriginCut(ctx, active.Snapshot, staged.ID(), cut, func(state OriginState) {
		if state.Origin == local {
			localSeq = state.LastSeq
		}
		switch {
		case delta != nil:
			if uint64(len(delta)) < cut.origins {
				delta = append(delta, state)
			}
		case builder != nil && scratchErr == nil:
			scratchErr = builder.add(ctx, state)
		}
	})
	if err != nil {
		return err
	}
	if builder != nil && scratchErr == nil {
		s.recovery, scratchErr = builder.finish(ctx)
	}
	if scratchErr != nil && relay.requiresOriginRecovery() {
		return fmt.Errorf("prepare selected Origin recovery image: %w", scratchErr)
	}
	if delta != nil {
		s.recovery, s.delta = base, delta
	}
	s.localSeq = localSeq
	return nil
}

type tarpOriginStage struct {
	batch *graphstore.GenerationBatch
	proof tarpOriginProofBuilder
}

func newTarpOriginStage(ctx context.Context, target *graphstore.Generation) *tarpOriginStage {
	batch := target.NewBatch(ctx, tarpOriginChunkRows, 1<<20)
	return &tarpOriginStage{
		batch: batch,
		proof: tarpOriginProofBuilder{emit: func(node tarpOriginFork) error {
			batch.Put(tarpOriginForkKey(batch.ID(), node.ref), node.bytes())
			return batch.Err()
		}},
	}
}

func (s *tarpOriginStage) add(state OriginState) error {
	raw := encodeTarpOrigin(state.LastSeq, state.LastHLC)
	if _, err := readTarpOrigin(raw, state.Origin); err != nil {
		return err
	}
	if err := s.proof.add(state.Origin, raw); err != nil {
		return err
	}
	s.batch.Put(tarpOriginKey(s.batch.ID(), state.Origin), raw)
	return s.batch.Err()
}

func (s *tarpOriginStage) finish() (tarpOriginProofRef, error) {
	root, err := s.proof.finish()
	if err != nil {
		return tarpOriginProofRef{}, err
	}
	if err := s.batch.Flush(); err != nil {
		return tarpOriginProofRef{}, err
	}
	return root, nil
}
