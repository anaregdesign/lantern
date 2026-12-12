package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/tarp"
)

const (
	tarpRelayOriginal      byte = 30
	tarpRelayOriginalByPos byte = 31
	relaySequenceWidth          = 8
	relayOriginalWidth          = len(hlc.NodeID{}) + relaySequenceWidth
	// Comparing deterministic Graph encodings can hold two Graph bodies
	// in addition to the replay reader's raw and decoded work.
	relayOriginalCompareBytes = 2 * tarpstorage.GraphMaxRecordBytes
)

var (
	errInvalidRelayOriginal = errors.New("invalid retained Original reference")
	errUnprovableOriginal   = errors.New("Original is outside the certified retained relay")
)

func tarpOriginalKey(gen uint64, original []byte) []byte {
	return append(tarpServiceKey(gen, tarpRelayOriginal), original...)
}

func tarpOriginalPositionKey(gen, position uint64) []byte {
	return binary.BigEndian.AppendUint64(tarpServiceKey(gen, tarpRelayOriginalByPos), position)
}

func relayOriginalIdentity(id hlc.NodeID, seq uint64) [relayOriginalWidth]byte {
	var identity [relayOriginalWidth]byte
	copy(identity[:], id[:])
	binary.BigEndian.PutUint64(identity[len(id):], seq)
	return identity
}

func (r *tarpRelay) retainedRelayBytes(key, raw []byte) uint64 {
	size := relayRecordBytes(key, raw)
	if r.requiresOriginRecovery() {
		// Both index rows have the same service prefix. One stores the
		// position by identity and the other owns reclamation by position.
		prefixWidth := len(key) - relaySequenceWidth
		size += uint64(2 * (prefixWidth + relayOriginalWidth + relaySequenceWidth))
	}
	return size
}

func readRelayOriginalReference(ctx context.Context, snap *tarp.Snapshot, key []byte, width int64) ([]byte, error) {
	return tarpstorage.GraphRecords.Read(ctx, snap, key, func(size int64) error {
		if size != width {
			return errInvalidRelayOriginal
		}
		return nil
	})
}

func stageRelayOriginal(gen uint64, batch graphstore.Writer, id hlc.NodeID, seq, position uint64) {
	identity := relayOriginalIdentity(id, seq)
	batch.Put(tarpOriginalKey(gen, identity[:]), binary.BigEndian.AppendUint64(nil, position))
	batch.Put(tarpOriginalPositionKey(gen, position), identity[:])
}

// Read both references before reclaiming either. A damaged reverse entry
// must not delete the Original for another still-retained position.
func checkRelayOriginalPair(ctx context.Context, snap *tarp.Snapshot, gen, position uint64) ([]byte, error) {
	identity, err := readRelayOriginalReference(ctx, snap, tarpOriginalPositionKey(gen, position), int64(relayOriginalWidth))
	if err != nil {
		return nil, errors.Join(errInvalidRelayOriginal, err)
	}
	forward, err := readRelayOriginalReference(ctx, snap, tarpOriginalKey(gen, identity), relaySequenceWidth)
	if err != nil {
		return nil, errors.Join(errInvalidRelayOriginal, err)
	}
	if binary.BigEndian.Uint64(forward) != position {
		return nil, errInvalidRelayOriginal
	}
	return identity, nil
}

// Each retained Original either has its immediate successor at a later Relay
// position or equals the exact primary frontier. The chain scan establishes
// the index bijection, so a successor reference cannot stand in for a row.
func validateIndexedRelayOrigin(ctx context.Context, view *graphstore.ReadView, cut tarpRelayCut,
	id hlc.NodeID, seq, position uint64, stamp hlc.Timestamp,
) error {
	var encoded [tarpOriginValueBytes]byte
	if _, err := readTarpOrigin(appendTarpOrigin(encoded[:0], seq, stamp), id); err != nil {
		return err
	}
	if seq != math.MaxUint64 {
		successor := relayOriginalIdentity(id, seq+1)
		raw, err := readRelayOriginalReference(ctx, view.Snapshot, tarpOriginalKey(view.Generation, successor[:]), relaySequenceWidth)
		if err == nil {
			next := binary.BigEndian.Uint64(raw)
			if next == 0 || next > cut.last {
				return errInvalidRelayOriginal
			}
			if next >= cut.first {
				if next <= position {
					return errors.New("relay has a noncontiguous origin sequence")
				}
				return nil
			}
		} else if !errors.Is(err, tarp.ErrNotFound) {
			return err
		}
	}
	raw, err := tarpstorage.GraphRecords.Read(ctx, view.Snapshot, tarpOriginKey(view.Generation, id), admitTarpOriginPrimaryWidth)
	if errors.Is(err, tarp.ErrNotFound) {
		return errors.New("relay terminal origin is missing from frontier")
	}
	if err != nil {
		return err
	}
	row, err := readTarpOrigin(raw, id)
	if err != nil {
		return err
	}
	// Missing a next index while primary progress is further ahead is a gap,
	// including when another retained row claims that later primary sequence.
	if row.LastSeq > seq {
		return errors.New("relay has a noncontiguous origin sequence")
	}
	return checkTarpRelayTerminal(row, seq, stamp)
}

// Startup has already joined every physically owned relay position to
// both indexes. Count the ranges to reject orphan rows without a resident set.
func verifyRelayOriginalIndexCounts(ctx context.Context, view *graphstore.ReadView, rows uint64) error {
	for _, index := range []struct {
		family byte
		suffix int
	}{
		{tarpRelayOriginal, relayOriginalWidth},
		{tarpRelayOriginalByPos, relaySequenceWidth},
	} {
		lo, hi := tarp.PrefixRange(tarpServiceKey(view.Generation, index.family))
		var count uint64
		keys := tarpstorage.GraphRecords.Keys(ctx, view.Snapshot, lo, hi, func(width int) error {
			if width != len(lo)+index.suffix {
				return errInvalidRelayOriginal
			}
			return nil
		})
		for _, err := range keys {
			if err != nil {
				return err
			}
			if count == rows {
				return errInvalidRelayOriginal
			}
			count++
		}
		if count != rows {
			return errInvalidRelayOriginal
		}
	}
	return ctx.Err()
}

// The serving cut prevents a publication or generation change between the
// durable locator and its acknowledged ring reference. The WAL payload is
// checked against that reference before comparing immutable origin evidence.
func (s *Executor) checkCommittedRemoteOriginal(ctx context.Context, origin hlc.NodeID, m *pb.Mutation, receipt receiptMutationEnvelope, proof *admittedRelayOriginal) error {
	if s.runtime == nil || s.runtime.tarp == nil || !s.runtime.tarp.requiresOriginRecovery() {
		return nil
	}
	pin, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return err
	}
	defer pin.close()
	cut, err := pin.manifest(ctx)
	if err != nil {
		return err
	}
	identity := relayOriginalIdentity(origin, m.GetSeq())
	view := pin.view
	raw, err := readRelayOriginalReference(ctx, view.Snapshot, tarpOriginalKey(view.Generation, identity[:]), relaySequenceWidth)
	if errors.Is(err, tarp.ErrNotFound) {
		return connect.NewError(connect.CodeUnavailable, errUnprovableOriginal)
	}
	if errors.Is(err, errInvalidRelayOriginal) {
		return connect.NewError(connect.CodeDataLoss, err)
	}
	if err != nil {
		return graphReadError(err)
	}
	position := binary.BigEndian.Uint64(raw)
	if position != 0 && position < cut.first {
		return connect.NewError(connect.CodeUnavailable, errUnprovableOriginal)
	}
	ref, retained := s.log.LookupRetainedReference(position)
	stored, ok := ref.Op.(relayOrigin)
	if position == 0 || position > cut.last || !retained || !ok || stored.Origin != origin || stored.Seq != m.GetSeq() {
		return connect.NewError(connect.CodeDataLoss, errInvalidRelayOriginal)
	}
	reverse, err := readRelayOriginalReference(ctx, view.Snapshot, tarpOriginalPositionKey(view.Generation, position), int64(relayOriginalWidth))
	switch {
	case errors.Is(err, tarp.ErrNotFound), errors.Is(err, errInvalidRelayOriginal):
		return connect.NewError(connect.CodeDataLoss, errInvalidRelayOriginal)
	case err != nil:
		return graphReadError(err)
	case !bytes.Equal(reverse, identity[:]):
		return connect.NewError(connect.CodeDataLoss, errInvalidRelayOriginal)
	}
	extra := int64(0)
	if receipt == nil {
		extra = relayOriginalCompareBytes
	}
	budget := pin.relay.relayDeliveryBudget
	if !budget.raw.TryAcquire(relayRawReadBytes + extra) {
		return connect.NewError(connect.CodeResourceExhausted, errRelayDeliveryBudget)
	}
	delivery := &relayDelivery{budget: budget, raw: true}
	defer delivery.release()
	if extra != 0 {
		defer budget.raw.Release(extra)
	}
	replay := tarpReplayView{view: view, owner: pin.relay}
	entry, err := replay.ReadContext(context.WithValue(ctx, relayDeliveryKey{}, delivery), ref)
	switch {
	case errors.Is(err, errRelayDeliveryBudget):
		return connect.NewError(connect.CodeResourceExhausted, err)
	case errors.Is(err, errInvalidRetainedRelay), errors.Is(err, tarp.ErrNotFound):
		return connect.NewError(connect.CodeDataLoss, errInvalidRelayOriginal)
	case err != nil:
		return graphReadError(err)
	}
	op, signed := unwrapNativeRelayOriginal(entry.Op)
	if (proof == nil) != (signed == nil) || proof != nil && proof.proof != signed.proof {
		return connect.NewError(connect.CodeDataLoss, errors.New("replication: conflicting committed Original proof"))
	}
	matches, err := matchesRemoteOriginal(op, m, receipt)
	if err != nil {
		return err
	}
	if !matches {
		return connect.NewError(connect.CodeDataLoss, errors.New("replication: conflicting committed Original"))
	}
	return nil
}

func matchesRemoteOriginal(op any, m *pb.Mutation, receipt receiptMutationEnvelope) (bool, error) {
	_, hasReceipt := receiptWALEnvelopeInfo(op)
	if hasReceipt != (receipt != nil) {
		return false, nil
	}
	if receipt != nil {
		stored, ok := op.(receiptMutationEnvelope)
		return ok && sameReceiptMutationIntent(stored, receipt), nil
	}
	original, ok := graphMutationFromLog(op)
	if !ok {
		return false, connect.NewError(connect.CodeDataLoss, errInvalidRelayOriginal)
	}
	return compareGraphOriginal(original, m)
}

func compareGraphOriginal(original, proposed *pb.Mutation) (bool, error) {
	stored, err := walwire.EncodeGraph(original, validateReceiptWALGraph)
	if err != nil {
		return false, connect.NewError(connect.CodeDataLoss, errInvalidRelayOriginal)
	}
	incoming, err := walwire.EncodeGraph(proposed, validateReceiptWALGraph)
	if err != nil {
		return false, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return bytes.Equal(stored, incoming), nil
}
