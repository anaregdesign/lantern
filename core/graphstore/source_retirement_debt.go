package graphstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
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

// Publish only acknowledged debt so a scrape can read both counts together.
func (db *DB) setSourceRetirementSample(sample sourceRetirementSample) {
	if sample.pairs == 0 {
		db.sourceRetirementSample.Store(nil)
		return
	}
	db.sourceRetirementSample.Store(&sample)
}

const (
	sourceRetirementFieldsBytes   = 3 * 8
	sourceRetirementMaximumScopes = tarp.MaxStagedApplyEntries
)

type sourceRetirementLedger struct {
	generation uint64
	scopes     uint64
	sourceRetirementSample
}

func (l sourceRetirementLedger) valid() bool {
	return l.generation != 0 && l.scopes > 0 && l.scopes <= sourceRetirementMaximumScopes &&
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
		for _, err := range tarpstorage.GraphRecords.Keys(ctx, snap, lower, upper, retireDescriptorKeyAdmission) {
			if err != nil {
				return sourceRetirementLedger{}, err
			}
			return sourceRetirementLedger{}, fmt.Errorf("%w: active Source retirement lacks its manifest locator", ErrInvalidManifest)
		}
	}
	if head.sourceRetirement == 0 {
		return sourceRetirementLedger{}, nil
	}
	marker, err := tarpstorage.GraphRecords.Read(ctx, snap, generationMarker(head.sourceRetirement), func(width int64) error {
		if width != 0 && (head.sourceRetirement == head.active || width != int64(len(snapshotGenerationMarker))) {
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
	if len(marker) != 0 && string(marker) != snapshotGenerationMarker {
		return sourceRetirementLedger{}, ErrInvalidManifest
	}
	key, err := sourceRetirementPrefix(head.sourceRetirement)
	if err != nil {
		return sourceRetirementLedger{}, err
	}
	raw, err := tarpstorage.GraphRecords.Read(ctx, snap, key, retirementRecordAdmission)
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

// Both passes borrow the same pin and must stage the same debt. Only the
// descriptors added by this writer are remembered. The existing ledger needs
// one aggregate read and, for each new scope, one exact duplicate check.
type sourceRetirementPreparation struct {
	ctx             context.Context
	snapshot        *tarp.Snapshot
	head            manifest
	ledger          sourceRetirementLedger
	loaded          bool
	seen            map[sourceRetirementIdentity][sha256.Size]byte
	candidate       *sourceCandidate
	seeds           map[string]sourceRetirementDebt
	copiesSurvivors bool
}

type sourceRetirementIdentity struct {
	edge        rowcodec.EdgeTuple
	incarnation uint64
}

type sourceRetirementPostimage struct {
	ledger          sourceRetirementLedger
	digest          [sha256.Size]byte
	copiesSurvivors bool
}

func (p *sourceRetirementPreparation) noteCopiedSurvivors() { p.copiesSurvivors = true }

func (p *sourceRetirementPreparation) sourceRetirementRoom() (uint64, error) {
	if p.snapshot == nil {
		return 0, nil
	}
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	if p.head.sourceRetirement != 0 && p.head.sourceRetirement != p.head.active {
		return 0, nil
	}
	if !p.loaded {
		ledger, err := readSourceRetirementLedger(p.ctx, p.snapshot, p.head)
		if err != nil {
			return 0, err
		}
		p.ledger, p.loaded = ledger, true
	}
	return sourceRetirementMaximumScopes - p.ledger.scopes, nil
}

func (p *sourceRetirementPreparation) prepareDebt(debt sourceRetirementDebt) (tarp.Entry, error) {
	room, err := p.sourceRetirementRoom()
	if err != nil {
		return tarp.Entry{}, err
	}
	if room == 0 {
		return tarp.Entry{}, ErrSourceRetirementPending
	}
	if debt.edge.Header.Generation != p.head.active {
		return tarp.Entry{}, fmt.Errorf("%w: Source retirement belongs to another generation", ErrInvalidManifest)
	}
	row, err := debt.descriptor()
	if err != nil {
		return tarp.Entry{}, err
	}
	if _, err := rowSize(p.head.active, row.Key, row.Value); err != nil {
		return tarp.Entry{}, err
	}
	if debt.pairs > math.MaxUint64-p.ledger.pairs || debt.encodedBytes > math.MaxUint64-p.ledger.encodedBytes {
		return tarp.Entry{}, fmt.Errorf("%w: Source retirement counters overflow", ErrInvalidManifest)
	}
	identity := sourceRetirementIdentity{edge: debt.edge, incarnation: debt.incarnation}
	if _, duplicate := p.seen[identity]; duplicate {
		return tarp.Entry{}, fmt.Errorf("%w: Source retirement scope staged twice", ErrInvalidManifest)
	}
	if p.head.sourceRetirement != 0 {
		_, err := tarpstorage.GraphRecords.Read(p.ctx, p.snapshot, row.Key, retirementRecordAdmission)
		if err == nil {
			return tarp.Entry{}, fmt.Errorf("%w: Source retirement scope already owned", ErrInvalidManifest)
		}
		if !errors.Is(err, tarp.ErrNotFound) {
			return tarp.Entry{}, err
		}
	}
	p.noteDescriptor(row, identity, 0)
	p.ledger.generation = p.head.active
	p.ledger.scopes++
	p.ledger.pairs += debt.pairs
	p.ledger.encodedBytes += debt.encodedBytes
	return row, nil
}

func (p *sourceRetirementPreparation) noteDescriptor(row tarp.Entry, identity sourceRetirementIdentity, operation byte) {
	if p.seen == nil {
		p.seen = make(map[sourceRetirementIdentity][sha256.Size]byte)
	}
	// The operation and value have fixed widths and frame the full key.
	digest := sha256.New()
	digest.Write([]byte{operation})
	digest.Write(row.Key)
	digest.Write(row.Value)
	var fingerprint [sha256.Size]byte
	digest.Sum(fingerprint[:0])
	p.seen[identity] = fingerprint
}

func (p *sourceRetirementPreparation) prepareCandidateSelection(db *DB, scope *sourceCandidateScope) ([]byte, error) {
	if scope.owner.db != db || db.sourceCandidate != scope.owner || scope.owner.generation != p.head.active ||
		p.candidate != nil && p.candidate != scope.owner {
		return nil, ErrGenerationChanged
	}
	if _, err := p.sourceRetirementRoom(); err != nil {
		return nil, err
	}
	debt := scope.debt
	row, err := debt.descriptor()
	if err != nil {
		return nil, err
	}
	identity := sourceRetirementIdentity{edge: debt.edge, incarnation: debt.incarnation}
	if _, duplicate := p.seen[identity]; duplicate || p.ledger.generation != scope.owner.generation ||
		p.ledger.scopes == 0 || p.ledger.pairs < debt.pairs || p.ledger.encodedBytes < debt.encodedBytes {
		return nil, ErrInvalidManifest
	}
	actual, err := tarpstorage.GraphRecords.Read(p.ctx, p.snapshot, row.Key, retirementRecordAdmission)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(actual, row.Value) {
		return nil, ErrGenerationChanged
	}
	key, err := rowcodec.EncodeEdgeKey(debt.edge)
	if err != nil {
		return nil, err
	}
	if p.seeds == nil {
		p.seeds = make(map[string]sourceRetirementDebt)
	}
	p.seeds[string(key)] = debt
	p.candidate = scope.owner
	p.noteDescriptor(row, identity, 1)
	p.ledger.scopes--
	p.ledger.pairs -= debt.pairs
	p.ledger.encodedBytes -= debt.encodedBytes
	return row.Key, nil
}

func (p *sourceRetirementPreparation) finalizeSourceRetirement() (tarp.Entry, sourceRetirementPostimage, error) {
	if len(p.seen) == 0 {
		return tarp.Entry{}, sourceRetirementPostimage{}, nil
	}
	if p.candidate != nil && uint64(len(p.seeds)) != p.candidate.scopes {
		return tarp.Entry{}, sourceRetirementPostimage{}, ErrInvalidManifest
	}
	key, err := sourceRetirementPrefix(p.ledger.generation)
	if err != nil {
		return tarp.Entry{}, sourceRetirementPostimage{}, err
	}
	// Compare the same set of descriptors even if preparation changes its
	// traversal order. Sorting only fingerprints avoids another key arena.
	fingerprints := make([][sha256.Size]byte, 0, len(p.seen))
	for _, fingerprint := range p.seen {
		fingerprints = append(fingerprints, fingerprint)
	}
	p.seen = nil
	slices.SortFunc(fingerprints, func(a, b [sha256.Size]byte) int { return bytes.Compare(a[:], b[:]) })
	digest := sha256.New()
	for _, fingerprint := range fingerprints {
		digest.Write(fingerprint[:])
	}
	postimage := sourceRetirementPostimage{ledger: p.ledger, copiesSurvivors: p.copiesSurvivors}
	digest.Sum(postimage.digest[:0])
	return tarp.Entry{Key: key, Value: p.ledger.encode()}, postimage, nil
}

func rejectDirectSourceRetirementEdit(key []byte) error {
	if len(key) >= 10 && key[0] == rowcodec.GraphDomain && key[9] == rowcodec.SourceRetirementFamily {
		return fmt.Errorf("%w: Source retirement requires its typed writer", ErrInvalidManifest)
	}
	return nil
}

func (b *boundedUpdate) stageSourceRetirementDebt(debt sourceRetirementDebt) error {
	if b.err == nil {
		row, err := b.prepareDebt(debt)
		b.err = err
		if err == nil {
			b.put(row.Key, row.Value)
		}
	}
	return b.err
}

func (p *rowUpdate) stageSourceRetirementDebt(debt sourceRetirementDebt) error {
	if p.err == nil {
		row, err := p.prepareDebt(debt)
		p.err = err
		if err == nil {
			p.setOwned(row.Key, row.Value, false)
		}
	}
	return p.err
}

func (b *boundedUpdate) consumeSourceCandidate(scope *sourceCandidateScope) error {
	if b.err == nil {
		key, err := b.prepareCandidateSelection(b.db, scope)
		b.err = err
		if err == nil && b.fits(key, nil) {
			b.batch.Delete(key)
		}
	}
	return b.err
}

func (p *rowUpdate) consumeSourceCandidate(scope *sourceCandidateScope) error {
	if p.err == nil {
		key, err := p.prepareCandidateSelection(p.db, scope)
		p.err = err
		if err == nil {
			p.setOwned(key, nil, true)
		}
	}
	return p.err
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
		for key, err := range tarpstorage.GraphRecords.Keys(ctx, snap, append(prefix, 0), upper, retireDescriptorKeyAdmission) {
			if err != nil {
				yield(sourceRetirementRecord{}, err)
				return
			}
			value, err := tarpstorage.GraphRecords.Read(ctx, snap, key, retirementRecordAdmission)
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
	value, err := tarpstorage.GraphRecords.Read(ctx, snap, key, retirementRecordAdmission)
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

type retiredSourceRows struct {
	debt    sourceRetirementDebt
	primary []byte
	order   []byte
}

func (s retiredSourceRows) primaryKeyBytes() int {
	return len(s.primary) + rowcodec.SourceIdentitySize
}

func (s retiredSourceRows) orderKeyBytes() int {
	return len(s.order) + sourceRetirementOrderSuffix
}

func (s retiredSourceRows) pairBytes() uint64 {
	return uint64(s.primaryKeyBytes() + sourceSize + s.orderKeyBytes())
}

func (d sourceRetirementDebt) inactiveRows(ctx context.Context, snap *tarp.Snapshot) (retiredSourceRows, error) {
	selected, err := readEdgeSourceSelection(ctx, nil, snap, d.edge)
	if err != nil {
		return retiredSourceRows{}, err
	}
	if selected.found && selected.header.incarnation == d.incarnation {
		return retiredSourceRows{}, fmt.Errorf("%w: Edge still selects its retired Sources", ErrInvalidManifest)
	}
	primary, err := rowcodec.SourceScopePrefix(d.edge, rowcodec.SourceFamily, d.incarnation)
	if err != nil {
		return retiredSourceRows{}, err
	}
	order, err := rowcodec.SourceScopePrefix(d.edge, rowcodec.SourceOrderFamily, d.incarnation)
	if err != nil {
		return retiredSourceRows{}, err
	}
	rows := retiredSourceRows{debt: d, primary: primary, order: order}
	size := rows.pairBytes()
	if d.encodedBytes/size != d.pairs || d.encodedBytes%size != 0 {
		return retiredSourceRows{}, fmt.Errorf("%w: retired Source bytes differ from the descriptor", ErrInvalidManifest)
	}
	return rows, nil
}

// pairsAt checks the matching order row for each admitted primary row.
// A partial turn stops before requesting the next key; a complete turn also
// checks that there is no excess primary row.
func (s retiredSourceRows) pairsAt(ctx context.Context, snap *tarp.Snapshot, limit uint64) iter.Seq2[retiredSourcePair, error] {
	return func(yield func(retiredSourcePair, error) bool) {
		var zero retiredSourcePair
		var read uint64
		lower, upper := tarp.PrefixRange(s.primary)
		for key, err := range tarpstorage.GraphRecords.Keys(ctx, snap, lower, upper, func(width int) error {
			if read == s.debt.pairs {
				return fmt.Errorf("%w: unexpected retired Source primary row", ErrInvalidManifest)
			}
			if width != s.primaryKeyBytes() {
				return fmt.Errorf("%w: invalid retired Source primary width", ErrInvalidManifest)
			}
			return nil
		}) {
			if err != nil {
				yield(zero, err)
				return
			}
			pair, err := s.readPair(ctx, snap, key)
			if !yield(pair, err) || err != nil {
				return
			}
			read++
			if read == limit && limit < s.debt.pairs {
				return
			}
		}
		if err := ctx.Err(); err != nil {
			yield(zero, err)
		} else if read != limit {
			yield(zero, fmt.Errorf("%w: retired Source primary rows differ from the descriptor", ErrInvalidManifest))
		}
	}
}

func (s retiredSourceRows) readPair(ctx context.Context, snap *tarp.Snapshot, key []byte) (retiredSourcePair, error) {
	identity := key[len(s.primary):]
	id, err := sourceIdentity(identity[0], [24]byte(identity[1:]))
	if err != nil {
		return retiredSourcePair{}, err
	}
	if id.Ordinal > s.debt.lastOrdinal {
		return retiredSourcePair{}, fmt.Errorf("%w: retired Source exceeds the former Edge ordinal", ErrInvalidManifest)
	}
	raw, err := tarpstorage.GraphRecords.Verify(ctx, snap, key, func(width int64) error {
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
	orderKey := make([]byte, 0, s.orderKeyBytes())
	orderKey = append(orderKey, s.order...)
	orderKey = append(rowcodec.AppendSourceOrderStamp(orderKey, source.HLC), identity...)
	_, err = tarpstorage.GraphRecords.Verify(ctx, snap, orderKey, func(width int64) error {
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
	rows, err := d.inactiveRows(ctx, snap)
	if err != nil {
		return err
	}
	for pair, err := range rows.pairsAt(ctx, snap, d.pairs) {
		if err != nil {
			return err
		}
		if visit != nil {
			visit(pair.primary)
		}
	}
	return rows.visitOrder(ctx, snap, visit)
}

func (s retiredSourceRows) visitOrder(ctx context.Context, snap *tarp.Snapshot, visit func(tarp.Entry)) error {
	var ordered uint64
	lower, upper := tarp.PrefixRange(s.order)
	for key, err := range tarpstorage.GraphRecords.Keys(ctx, snap, lower, upper, func(width int) error {
		if ordered == s.debt.pairs {
			return fmt.Errorf("%w: unexpected retired Source order row", ErrInvalidManifest)
		}
		if width != s.orderKeyBytes() {
			return fmt.Errorf("%w: invalid retired Source order key width", ErrInvalidManifest)
		}
		return nil
	}) {
		if err != nil {
			return err
		}
		ordered++
		if visit != nil {
			visit(tarp.Entry{Key: key})
		}
	}
	if ordered != s.debt.pairs {
		return fmt.Errorf("%w: retired Source order totals differ from the descriptor", ErrInvalidManifest)
	}
	return ctx.Err()
}
