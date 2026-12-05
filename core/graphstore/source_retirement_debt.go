package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

// sourceRetirementDebt describes exactly one inactive Source namespace.
// The manifest names its generation, so reopen and cleanup only need one
// descriptor even if the selected graph has already moved to another image.
type sourceRetirementDebt struct {
	edge         rowcodec.EdgeTuple
	incarnation  uint64
	lastOrdinal  uint64
	pairs        uint64
	encodedBytes uint64
}

type sourceRetirementSample struct {
	pairs        uint64
	encodedBytes uint64
}

func (d sourceRetirementDebt) sample() sourceRetirementSample {
	return sourceRetirementSample{pairs: d.pairs, encodedBytes: d.encodedBytes}
}

// Publish only acknowledged debt so a scrape can read both counts together.
func (db *DB) setSourceRetirementSample(sample sourceRetirementSample) {
	if sample.pairs == 0 {
		db.sourceRetirementSample.Store(nil)
		return
	}
	db.sourceRetirementSample.Store(&sample)
}

const sourceRetirementFieldsBytes = 4 * 8

func (d sourceRetirementDebt) encode() ([]byte, error) {
	if d.edge.Header.Domain != rowcodec.GraphDomain || d.edge.Header.Family != rowcodec.EdgeFamily ||
		d.edge.Header.Generation == 0 || d.incarnation == 0 || d.pairs == 0 || d.encodedBytes == 0 {
		return nil, ErrInvalidManifest
	}
	key, err := rowcodec.EncodeEdgeKey(d.edge)
	if err != nil {
		return nil, err
	}
	row := make([]byte, 0, sourceRetirementFieldsBytes+len(key))
	row = binary.BigEndian.AppendUint64(row, d.incarnation)
	row = binary.BigEndian.AppendUint64(row, d.lastOrdinal)
	row = binary.BigEndian.AppendUint64(row, d.pairs)
	row = binary.BigEndian.AppendUint64(row, d.encodedBytes)
	return append(row, key...), nil
}

func decodeSourceRetirementDebt(raw []byte, generation uint64) (sourceRetirementDebt, error) {
	if len(raw) <= sourceRetirementFieldsBytes {
		return sourceRetirementDebt{}, ErrInvalidManifest
	}
	edge, err := rowcodec.EdgeTupleCodec.Decode(raw[sourceRetirementFieldsBytes:])
	if err != nil || edge.Header != (rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: generation, Family: rowcodec.EdgeFamily}) {
		return sourceRetirementDebt{}, ErrInvalidManifest
	}
	debt := sourceRetirementDebt{
		edge: edge, incarnation: binary.BigEndian.Uint64(raw[:8]), lastOrdinal: binary.BigEndian.Uint64(raw[8:16]),
		pairs: binary.BigEndian.Uint64(raw[16:24]), encodedBytes: binary.BigEndian.Uint64(raw[24:32]),
	}
	if debt.incarnation == 0 || debt.pairs == 0 || debt.encodedBytes == 0 {
		return sourceRetirementDebt{}, ErrInvalidManifest
	}
	return debt, nil
}

func sourceRetirementKey(generation uint64) ([]byte, error) {
	return rowcodec.FamilyPrefix(generation, rowcodec.SourceRetirementFamily)
}

func readSourceRetirementDebt(ctx context.Context, snap *tarp.Snapshot, head manifest) (sourceRetirementDebt, error) {
	if head.sourceRetirement != head.active {
		activeKey, err := sourceRetirementKey(head.active)
		if err != nil {
			return sourceRetirementDebt{}, err
		}
		found, err := rowExists(ctx, snap, string(activeKey))
		if err != nil {
			return sourceRetirementDebt{}, err
		}
		if found {
			return sourceRetirementDebt{}, fmt.Errorf("%w: active Source retirement lacks its manifest locator", ErrInvalidManifest)
		}
	}
	if head.sourceRetirement == 0 {
		return sourceRetirementDebt{}, nil
	}
	_, err := snap.GetContextWithAdmission(ctx, generationMarker(head.sourceRetirement), func(width int64) error {
		if width != 0 {
			return ErrInvalidManifest
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return sourceRetirementDebt{}, fmt.Errorf("%w: missing retired Source generation", ErrInvalidManifest)
	}
	if err != nil {
		return sourceRetirementDebt{}, err
	}
	key, err := sourceRetirementKey(head.sourceRetirement)
	if err != nil {
		return sourceRetirementDebt{}, err
	}
	raw, err := snap.GetContext(ctx, key)
	if errors.Is(err, tarp.ErrNotFound) {
		return sourceRetirementDebt{}, fmt.Errorf("%w: missing Source retirement descriptor", ErrInvalidManifest)
	}
	if err != nil {
		return sourceRetirementDebt{}, err
	}
	return decodeSourceRetirementDebt(raw, head.sourceRetirement)
}

type retiredSourcePair struct {
	primary tarp.Entry
	order   []byte
}

func (p retiredSourcePair) encodedBytes() uint64 {
	return uint64(len(p.primary.Key)) + uint64(len(p.primary.Value)) + uint64(len(p.order))
}

// pairsAt walks one retired scope in primary order. Each result includes the
// validated matching order key, with no retained collection of Source rows.
func (d sourceRetirementDebt) pairsAt(ctx context.Context, snap *tarp.Snapshot) iter.Seq2[retiredSourcePair, error] {
	return func(yield func(retiredSourcePair, error) bool) {
		var zero retiredSourcePair
		selected, err := readEdgeSourceSelection(ctx, nil, snap, d.edge)
		if err != nil {
			yield(zero, err)
			return
		}
		if selected.found && selected.header.incarnation == d.incarnation {
			yield(zero, fmt.Errorf("%w: Edge still selects its retired Sources", ErrInvalidManifest))
			return
		}
		primary, err := rowcodec.SourceScopePrefix(d.edge, rowcodec.SourceFamily, d.incarnation)
		if err != nil {
			yield(zero, err)
			return
		}
		order, err := rowcodec.SourceScopePrefix(d.edge, rowcodec.SourceOrderFamily, d.incarnation)
		if err != nil {
			yield(zero, err)
			return
		}
		lower, upper := tarp.PrefixRange(primary)
		for key, err := range snap.KeysRangeWithAdmission(ctx, lower, upper, func(width int) error {
			if width != len(primary)+rowcodec.SourceIdentitySize {
				return fmt.Errorf("%w: invalid retired Source primary width", ErrInvalidManifest)
			}
			return nil
		}) {
			if err != nil {
				yield(zero, err)
				return
			}
			pair, err := d.readPair(ctx, snap, key, key[len(primary):], order)
			if !yield(pair, err) || err != nil {
				return
			}
		}
	}
}

func (d sourceRetirementDebt) readPair(ctx context.Context, snap *tarp.Snapshot, key, identity, order []byte) (retiredSourcePair, error) {
	id, err := sourceIdentity(identity[0], [24]byte(identity[1:]))
	if err != nil {
		return retiredSourcePair{}, err
	}
	if id.Ordinal > d.lastOrdinal {
		return retiredSourcePair{}, fmt.Errorf("%w: retired Source exceeds the former Edge ordinal", ErrInvalidManifest)
	}
	raw, err := snap.GetDataWithAdmission(ctx, key, func(width int64) error {
		if width != sourceSize {
			return fmt.Errorf("%w: invalid retired Source width", ErrInvalidManifest)
		}
		return nil
	})
	if err != nil {
		return retiredSourcePair{}, err
	}
	source, err := id.decode(raw)
	if err != nil {
		return retiredSourcePair{}, err
	}
	orderKey := make([]byte, 0, len(order)+rowcodec.HLCSize+rowcodec.SourceIdentitySize)
	orderKey = append(orderKey, order...)
	orderKey = append(rowcodec.AppendSourceOrderStamp(orderKey, source.HLC), identity...)
	_, err = snap.GetDataWithAdmission(ctx, orderKey, func(width int64) error {
		if width != 0 {
			return fmt.Errorf("%w: invalid retired Source order row", ErrInvalidManifest)
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return retiredSourcePair{}, fmt.Errorf("%w: missing retired Source order row", ErrInvalidManifest)
	}
	if err != nil {
		return retiredSourcePair{}, err
	}
	return retiredSourcePair{primary: tarp.Entry{Key: key, Value: raw}, order: orderKey}, nil
}

// visitRows checks exact primary/order coverage under this inactive scope.
// The charge describes ordered application key and value bytes. Every primary
// has a distinct matching order key, so an equal order count rules out extras.
func (d sourceRetirementDebt) visitRows(ctx context.Context, snap *tarp.Snapshot, visit func(tarp.Entry)) error {
	var pairs, encoded uint64
	for pair, err := range d.pairsAt(ctx, snap) {
		if err != nil {
			return err
		}
		if pairs == d.pairs || pair.encodedBytes() > d.encodedBytes-encoded {
			return fmt.Errorf("%w: retired Sources exceed the descriptor", ErrInvalidManifest)
		}
		pairs++
		encoded += pair.encodedBytes()
		if visit != nil {
			visit(pair.primary)
		}
	}
	if pairs != d.pairs || encoded != d.encodedBytes {
		return fmt.Errorf("%w: retired Source totals differ from the descriptor", ErrInvalidManifest)
	}
	return d.visitOrder(ctx, snap, visit)
}

func (d sourceRetirementDebt) visitOrder(ctx context.Context, snap *tarp.Snapshot, visit func(tarp.Entry)) error {
	order, err := rowcodec.SourceScopePrefix(d.edge, rowcodec.SourceOrderFamily, d.incarnation)
	if err != nil {
		return err
	}
	var ordered uint64
	lower, upper := tarp.PrefixRange(order)
	for key, err := range snap.KeysRangeWithAdmission(ctx, lower, upper, func(width int) error {
		if width != len(order)+rowcodec.HLCSize+rowcodec.SourceIdentitySize {
			return fmt.Errorf("%w: invalid retired Source order key width", ErrInvalidManifest)
		}
		return nil
	}) {
		if err != nil {
			return err
		}
		if ordered == d.pairs {
			return fmt.Errorf("%w: unexpected retired Source order row", ErrInvalidManifest)
		}
		ordered++
		if visit != nil {
			visit(tarp.Entry{Key: key})
		}
	}
	if ordered != d.pairs {
		return fmt.Errorf("%w: retired Source order totals differ from the descriptor", ErrInvalidManifest)
	}
	return ctx.Err()
}
