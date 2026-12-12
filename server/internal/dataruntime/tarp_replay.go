package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
)

var errInvalidRetainedRelay = errors.New("invalid retained Tarp relay row")

type relayOrigin struct {
	Digest [32]byte
	Origin hlc.NodeID
	Seq    uint64
	bytes  uint64
}

func (r relayOrigin) RetainedStorageBytes() uint64 { return r.bytes }

// Charge the base relay key and value, including the chain prefix and union
// envelope. Native Original references are charged by retainedRelayBytes.
func relayRecordBytes(key, value []byte) uint64 {
	return uint64(len(key)) + uint64(len(value))
}

func retainedOrigin(entry mutationlog.Entry) (hlc.NodeID, uint64, bool) {
	if ref, ok := entry.Op.(relayOrigin); ok {
		return ref.Origin, ref.Seq, ref.Origin != (hlc.NodeID{}) && ref.Seq != 0
	}
	op, _ := unwrapNativeRelayOriginal(entry.Op)
	m, ok := graphMutationFromLog(op)
	if !ok || len(m.GetOrigin()) != len(hlc.NodeID{}) {
		return hlc.NodeID{}, 0, false
	}
	return hlc.NodeID(m.GetOrigin()), m.GetSeq(), true
}

func (r *tarpRelay) CheckReference(entry mutationlog.Entry, ringOp mutationlog.MutationOp) {
	ref, ok := ringOp.(relayOrigin)
	id, seq, valid := retainedOrigin(entry)
	if !ok || !valid || ref.Origin != id || ref.Seq != seq || ref.bytes == 0 {
		panic("dataruntime: committed Tarp relay lost its validated reference")
	}
}

type tarpReplayView struct {
	view  *graphstore.ReadView
	owner *tarpRelay
}

func (r *tarpRelay) Pin() (mutationlog.RetainedReader, error) {
	if fault := r.replayReadFault.Load(); fault != nil {
		return nil, *fault
	}
	v, err := r.db.Read()
	if err != nil {
		r.replayReadFault.CompareAndSwap(nil, &err)
		return nil, err
	}
	return &tarpReplayView{view: v, owner: r}, nil
}

func (r *tarpReplayView) Close() error { return r.view.Close() }

func (r *tarpReplayView) Read(ref mutationlog.Entry) (mutationlog.Entry, error) {
	return r.ReadContext(context.Background(), ref)
}

func (r *tarpReplayView) ReadContext(ctx context.Context, ref mutationlog.Entry) (result mutationlog.Entry, readErr error) {
	delivery, _ := ctx.Value(relayDeliveryKey{}).(*relayDelivery)
	if delivery != nil {
		// The plain generated decoder owns every decoded string/byte slice.
		// Complex/uncertified arms keep raw ownership until their consumer
		// finishes because their validators and projections differ.
		defer func() {
			if !delivery.fallback {
				delivery.releaseRaw()
			}
		}()
	}
	defer func() {
		if readErr != nil && !errors.Is(readErr, context.Canceled) && !errors.Is(readErr, context.DeadlineExceeded) &&
			!errors.Is(readErr, errRelayDeliveryBudget) {
			r.owner.replayReadFault.CompareAndSwap(nil, &readErr)
		}
	}()
	key := tarpEntryKey(r.view.Generation, ref.Seq)
	raw, err := r.view.Snapshot.GetContext(ctx, key)
	if err != nil {
		return mutationlog.Entry{}, err
	}
	if len(raw) <= 32 {
		return mutationlog.Entry{}, fmt.Errorf("%w: truncated Tarp replay entry", errInvalidRetainedRelay)
	}
	identity, ok := ref.Op.(relayOrigin)
	if !ok || identity.bytes != r.owner.retainedRelayBytes(key, raw) ||
		tarpEntryDigest([32]byte(raw[:32]), ref.Seq, raw[32:]) != identity.Digest {
		return mutationlog.Entry{}, fmt.Errorf("%w: Tarp replay payload differs from committed size or digest", errInvalidRetainedRelay)
	}
	op, err := decodeReceiptWALUnionForDelivery(raw[32:], delivery)
	if err != nil {
		if errors.Is(err, errRelayDeliveryBudget) {
			return mutationlog.Entry{}, err
		}
		return mutationlog.Entry{}, errors.Join(errInvalidRetainedRelay, err)
	}
	if !matchesDecodedRelay(op, identity, ref.HLC, r.owner.namespace) {
		return mutationlog.Entry{}, fmt.Errorf("%w: Tarp replay entry differs from committed identity", errInvalidRetainedRelay)
	}
	if err := r.owner.verifyRetainedAuthorOriginal(op, raw[32:]); err != nil {
		return mutationlog.Entry{}, errors.Join(errInvalidRetainedRelay, err)
	}
	ref.Op = op
	return ref, nil
}

// matchesDecodedRelay accepts only operations returned by the WAL decoder.
// These receipt variants have already reproduced their canonical protobuf
// body during decode, so the immutable envelope header supplies the same
// proof without allocating another complete projection. Other variants may
// validate additional wire constraints when projected.
func matchesDecodedRelay(op mutationlog.MutationOp, ref relayOrigin, stamp hlc.Timestamp, namespace string) bool {
	if ref.Origin == (hlc.NodeID{}) || ref.Seq == 0 {
		return false
	}
	op, _ = unwrapNativeRelayOriginal(op)
	var origin hlc.NodeID
	var seq uint64
	var clock hlc.Timestamp
	var format string
	switch value := op.(type) {
	case *graphMutationEnvelope:
		origin, seq, clock, format = value.Origin, value.OriginSeq, value.HLC, value.NamespaceFormat
	case *vertexPutReceiptEnvelope:
		origin, seq, clock, format = value.Origin, value.OriginSeq, value.HLC, value.NamespaceFormat
	case *vertexDeleteReceiptEnvelope:
		origin, seq, clock, format = value.Origin, value.OriginSeq, value.HLC, value.NamespaceFormat
	default:
		m, ok := graphMutationFromLog(op)
		return ok && m.GetSeq() == ref.Seq && bytes.Equal(m.GetOrigin(), ref.Origin[:]) &&
			hlcFromProto(m.GetHlc()).Equal(stamp) && m.GetNamespaceFormat() == namespace
	}
	return origin == ref.Origin && seq == ref.Seq && clock.Equal(stamp) && format == namespace
}
