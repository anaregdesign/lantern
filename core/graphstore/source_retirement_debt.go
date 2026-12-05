package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

// sourceRetirementDebt describes exactly one inactive Source namespace.
// The manifest locates the ledger in the generation that owns its scopes.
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

const (
	sourceRetirementFieldsBytes = 3 * 8
	maxSourceRetirementScopes   = 1 << 14
)

type sourceRetirementLedger struct {
	generation uint64
	scopes     uint64
	sourceRetirementSample
}

func (l sourceRetirementLedger) valid() bool {
	return l.generation != 0 && l.scopes > 0 && l.scopes <= maxSourceRetirementScopes &&
		l.pairs >= l.scopes && l.encodedBytes >= l.pairs
}

func (l sourceRetirementLedger) encode() []byte {
	return encodeRetirementCounts(l.scopes, l.pairs, l.encodedBytes)
}

func encodeRetirementCounts(first, pairs, encodedBytes uint64) []byte {
	row := binary.BigEndian.AppendUint64(make([]byte, 0, sourceRetirementFieldsBytes), first)
	row = binary.BigEndian.AppendUint64(row, pairs)
	return binary.BigEndian.AppendUint64(row, encodedBytes)
}

func decodeSourceRetirementLedger(raw []byte, generation uint64) (sourceRetirementLedger, error) {
	if len(raw) != sourceRetirementFieldsBytes {
		return sourceRetirementLedger{}, ErrInvalidManifest
	}
	ledger := sourceRetirementLedger{
		generation: generation, scopes: binary.BigEndian.Uint64(raw),
		sourceRetirementSample: sourceRetirementSample{pairs: binary.BigEndian.Uint64(raw[8:]), encodedBytes: binary.BigEndian.Uint64(raw[16:])},
	}
	if !ledger.valid() {
		return sourceRetirementLedger{}, ErrInvalidManifest
	}
	return ledger, nil
}

func sourceRetirementPrefix(generation uint64) ([]byte, error) {
	return rowcodec.FamilyPrefix(generation, rowcodec.SourceRetirementFamily)
}

// Descriptor keys have the same tuple order as both scoped Source families.
func sourceRetirementScopeKey(edge rowcodec.EdgeTuple, incarnation uint64) ([]byte, error) {
	if edge.Header.Domain != rowcodec.GraphDomain || edge.Header.Family != rowcodec.EdgeFamily ||
		edge.Header.Generation == 0 || incarnation == 0 {
		return nil, ErrInvalidManifest
	}
	edge.Header.Family = rowcodec.SourceRetirementFamily
	key, err := rowcodec.EncodeEdgeKey(edge)
	if err != nil {
		return nil, err
	}
	return binary.BigEndian.AppendUint64(key, incarnation), nil
}

func decodeSourceRetirementDebt(key, raw []byte, generation uint64) (sourceRetirementDebt, error) {
	if len(key) <= 18 || len(raw) != sourceRetirementFieldsBytes {
		return sourceRetirementDebt{}, ErrInvalidManifest
	}
	edge, err := rowcodec.EdgeTupleCodec.Decode(key[:len(key)-8])
	if err != nil || edge.Header != (rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: generation, Family: rowcodec.SourceRetirementFamily}) {
		return sourceRetirementDebt{}, ErrInvalidManifest
	}
	edge.Header.Family = rowcodec.EdgeFamily
	debt := sourceRetirementDebt{
		edge: edge, incarnation: binary.BigEndian.Uint64(key[len(key)-8:]), lastOrdinal: binary.BigEndian.Uint64(raw),
		pairs: binary.BigEndian.Uint64(raw[8:]), encodedBytes: binary.BigEndian.Uint64(raw[16:]),
	}
	if debt.incarnation == 0 || debt.pairs == 0 || debt.encodedBytes < debt.pairs {
		return sourceRetirementDebt{}, ErrInvalidManifest
	}
	return debt, nil
}

func (d sourceRetirementDebt) descriptor() (tarp.Entry, error) {
	key, err := sourceRetirementScopeKey(d.edge, d.incarnation)
	if err != nil || d.pairs == 0 || d.encodedBytes < d.pairs {
		return tarp.Entry{}, ErrInvalidManifest
	}
	return tarp.Entry{Key: key, Value: encodeRetirementCounts(d.lastOrdinal, d.pairs, d.encodedBytes)}, nil
}

func readSourceRetirementLedger(ctx context.Context, snap *tarp.Snapshot, head manifest) (sourceRetirementLedger, error) {
	if head.sourceRetirement != head.active {
		activeKey, err := sourceRetirementPrefix(head.active)
		if err != nil {
			return sourceRetirementLedger{}, err
		}
		lower, upper := tarp.PrefixRange(activeKey)
		for _, err := range snap.KeysRangeWithAdmission(ctx, lower, upper, retireDescriptorKeyAdmission) {
			if err != nil {
				return sourceRetirementLedger{}, err
			}
			return sourceRetirementLedger{}, fmt.Errorf("%w: active Source retirement lacks its manifest locator", ErrInvalidManifest)
		}
	}
	if head.sourceRetirement == 0 {
		return sourceRetirementLedger{}, nil
	}
	_, err := snap.GetContextWithAdmission(ctx, generationMarker(head.sourceRetirement), func(width int64) error {
		if width != 0 {
			return ErrInvalidManifest
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return sourceRetirementLedger{}, fmt.Errorf("%w: missing retired Source generation", ErrInvalidManifest)
	}
	if err != nil {
		return sourceRetirementLedger{}, err
	}
	key, err := sourceRetirementPrefix(head.sourceRetirement)
	if err != nil {
		return sourceRetirementLedger{}, err
	}
	raw, err := snap.GetContextWithAdmission(ctx, key, retirementRecordAdmission)
	if errors.Is(err, tarp.ErrNotFound) {
		return sourceRetirementLedger{}, fmt.Errorf("%w: missing Source retirement ledger", ErrInvalidManifest)
	}
	if err != nil {
		return sourceRetirementLedger{}, err
	}
	return decodeSourceRetirementLedger(raw, head.sourceRetirement)
}

func retireDescriptorKeyAdmission(width int) error {
	if width > maxRecordBytes {
		return ErrInvalidManifest
	}
	return nil
}

func retirementRecordAdmission(width int64) error {
	if width != sourceRetirementFieldsBytes {
		return ErrInvalidManifest
	}
	return nil
}

type sourceRetirementRecord struct {
	tarp.Entry
	debt sourceRetirementDebt
}

func (l sourceRetirementLedger) records(ctx context.Context, snap *tarp.Snapshot) iter.Seq2[sourceRetirementRecord, error] {
	return func(yield func(sourceRetirementRecord, error) bool) {
		if l.generation == 0 {
			return
		}
		prefix, err := sourceRetirementPrefix(l.generation)
		if err != nil {
			yield(sourceRetirementRecord{}, err)
			return
		}
		_, upper := tarp.PrefixRange(prefix)
		remaining := l
		for key, err := range snap.KeysRangeWithAdmission(ctx, append(prefix, 0), upper, retireDescriptorKeyAdmission) {
			if err != nil {
				yield(sourceRetirementRecord{}, err)
				return
			}
			value, err := snap.GetContextWithAdmission(ctx, key, retirementRecordAdmission)
			if err != nil {
				yield(sourceRetirementRecord{}, err)
				return
			}
			debt, err := decodeSourceRetirementDebt(key, value, l.generation)
			if err != nil || remaining.scopes == 0 || debt.pairs > remaining.pairs || debt.encodedBytes > remaining.encodedBytes {
				yield(sourceRetirementRecord{}, ErrInvalidManifest)
				return
			}
			remaining.scopes--
			remaining.pairs -= debt.pairs
			remaining.encodedBytes -= debt.encodedBytes
			if !yield(sourceRetirementRecord{Entry: tarp.Entry{Key: key, Value: value}, debt: debt}, nil) {
				return
			}
		}
		if remaining.scopes != 0 || remaining.pairs != 0 || remaining.encodedBytes != 0 {
			yield(sourceRetirementRecord{}, fmt.Errorf("%w: Source retirement ledger does not match its descriptors", ErrInvalidManifest))
		}
	}
}

// visitRows verifies every descriptor's exact physical pairs and totals. A
// physical witness includes the fixed ledger, then each descriptor and its
// primary and ordered rows in descriptor order.
func (l sourceRetirementLedger) visitRows(ctx context.Context, snap *tarp.Snapshot, visit func(tarp.Entry)) error {
	if l.generation == 0 {
		return nil
	}
	if visit != nil {
		key, err := sourceRetirementPrefix(l.generation)
		if err != nil {
			return err
		}
		visit(tarp.Entry{Key: key, Value: l.encode()})
	}
	for record, err := range l.records(ctx, snap) {
		if err != nil {
			return err
		}
		if visit != nil {
			visit(record.Entry)
		}
		if err := record.debt.visitRows(ctx, snap, visit); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// ownsScope verifies a single detached scope without constructing a catalog.
func (l sourceRetirementLedger) ownsScope(ctx context.Context, snap *tarp.Snapshot, edge rowcodec.EdgeTuple, incarnation uint64) (bool, error) {
	if l.generation == 0 || edge.Header.Generation != l.generation {
		return false, nil
	}
	key, err := sourceRetirementScopeKey(edge, incarnation)
	if err != nil {
		return false, err
	}
	value, err := snap.GetContextWithAdmission(ctx, key, retirementRecordAdmission)
	if errors.Is(err, tarp.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = decodeSourceRetirementDebt(key, value, l.generation)
	return err == nil, err
}

type retiredSourceFilter struct {
	ledger sourceRetirementLedger
	prefix []byte
	owned  bool
}

// matchesSource borrows and remembers one exact Source scope. Raw hashing can
// still visit every physical record before a logical comparison filters it.
func (f *retiredSourceFilter) matchesSource(ctx context.Context, snap *tarp.Snapshot, family byte, key []byte) (bool, error) {
	if f.ledger.generation == 0 {
		return false, nil
	}
	suffix := rowcodec.SourceIdentitySize
	if family == rowcodec.SourceOrderFamily {
		suffix += rowcodec.HLCSize
	}
	if len(key) <= 18+suffix { // Includes the empty order-family marker.
		return false, nil
	}
	prefix := key[:len(key)-suffix]
	if bytes.Equal(prefix, f.prefix) {
		return f.owned, nil
	}
	f.prefix = append(f.prefix[:0], prefix...)
	f.owned = false
	edge, err := rowcodec.EdgeTupleCodec.Decode(prefix[:len(prefix)-8])
	if err != nil { // The caller still validates any unmatched physical row.
		return false, nil
	}
	edge.Header.Family = rowcodec.EdgeFamily
	incarnation := binary.BigEndian.Uint64(prefix[len(prefix)-8:])
	if incarnation == 0 {
		return false, nil
	}
	f.owned, err = f.ledger.ownsScope(ctx, snap, edge, incarnation)
	return f.owned, err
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
