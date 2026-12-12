package search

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
	"time"

	"github.com/anaregdesign/lantern/core/search/internal/analysis"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

const (
	diskBuildBatchBytes = 4 << 20
	// A batch of tiny posting keys can use little DATA space while copying
	// many B+tree pages. An unpublished base can flush at this row boundary.
	diskBuildBatchOperations = 512
	diskBatchCopies          = 3
	diskBatchOpBytes         = 128
)

// Base zero is outside the build and enumeration domain.
var diskRetiredBaseFloorKey = diskKey(0, diskMarker)

type diskInputSuffix struct {
	Class uint8
	Term  string
	ID    uint64
}

var diskInputCodec = mustDiskOrderedCodec[diskInputSuffix]()

func mustDiskOrderedCodec[T any]() tarp.Codec[T] {
	codec, err := tarp.NewOrderedCodec[T]()
	if err != nil {
		panic(err)
	}
	return codec
}

type diskBuildBatch struct {
	db               *tarpstorage.SearchDB
	batch            tarp.WriteBatch
	sizer            tarp.WriteBatchSizer
	bytes            int
	records          uint64
	scratchBytes     uint64
	reserveWorkspace func(uint64) error
}

func diskBatchWorkspaceBytes(bytes uint64, entries int) (uint64, error) {
	// Charge the queued payload and allowance for copies, entry metadata
	// and backing growth. This does not account for Tarp's internal Apply.
	ops := uint64(entries) * diskBatchOpBytes
	if bytes > (math.MaxUint64-ops)/diskBatchCopies {
		return 0, ErrPreparationScratch
	}
	return bytes*diskBatchCopies + ops, nil
}

func (b *diskBuildBatch) admitWorkspace(scratch uint64, bytes, entries int) error {
	if b.reserveWorkspace == nil {
		return nil
	}
	staged, err := diskBatchWorkspaceBytes(uint64(bytes), entries)
	if err != nil {
		return err
	}
	if scratch > math.MaxUint64-staged {
		return ErrPreparationScratch
	}
	return b.reserveWorkspace(staged + scratch)
}

func (b *diskBuildBatch) admitScratch(bytes uint64) error {
	return b.admitWorkspace(bytes, b.bytes, b.batch.Len())
}

func (b *diskBuildBatch) admitExtra(bytes uint64) error {
	return b.admitScratch(b.scratchBytes + bytes)
}

func (b *diskBuildBatch) retainScratch(bytes uint64) error {
	b.scratchBytes = bytes
	return b.admitScratch(bytes)
}

func (b *diskBuildBatch) tupleKey(base uint64, family uint8, suffix ...any) ([]byte, error) {
	if b.reserveWorkspace != nil {
		if err := b.admitExtra(diskKeySuffixWork(suffix)); err != nil {
			return nil, err
		}
	}
	return diskKey(base, family, suffix...), nil
}

func (b *diskBuildBatch) reservePut(ctx context.Context, key []byte, valueBytes int, encodeBytes uint64, final bool) error {
	outer := b.scratchBytes
	// The output key remains live if the existing batch must flush first.
	b.scratchBytes += diskSliceBytes(key)
	defer func() { b.scratchBytes = outer }()
	if err := b.reserve(ctx, len(key), valueBytes, encodeBytes); err != nil {
		return err
	}
	if final {
		if b.records == math.MaxUint64 {
			return diskInvalid("record count exhausted")
		}
		b.records++
	}
	return nil
}

func (b *diskBuildBatch) put(ctx context.Context, key, value []byte, final bool) error {
	if err := b.reservePut(ctx, key, len(value), 0, final); err != nil {
		return err
	}
	b.batch.Put(key, value)
	return nil
}

func (b *diskBuildBatch) putEncoded(ctx context.Context, key []byte, size int, encode func([]byte) []byte) error {
	if err := b.reservePut(ctx, key, size, uint64(size), true); err != nil {
		return err
	}
	b.batch.Put(key, encode(make([]byte, 0, size)))
	return nil
}

func (b *diskBuildBatch) remove(ctx context.Context, key []byte) error {
	if err := b.reserve(ctx, len(key), 0, 0); err != nil {
		return err
	}
	b.batch.Delete(key)
	return nil
}

func (b *diskBuildBatch) reserve(ctx context.Context, keyBytes, valueBytes int, encodeBytes uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	size := keyBytes + valueBytes
	next := b.sizer
	err := next.Add(uint64(keyBytes), uint64(valueBytes))
	if b.batch.Len() != 0 && (err != nil || size > diskBuildBatchBytes-b.bytes || b.batch.Len() == diskBuildBatchOperations) {
		if err := b.flush(); err != nil {
			return err
		}
		next = b.sizer
		err = next.Add(uint64(keyBytes), uint64(valueBytes))
	}
	if err != nil {
		return err
	}
	// Only the new batch overlaps an exact-size encoder destination.
	if err := b.admitWorkspace(b.scratchBytes+encodeBytes, b.bytes+size, b.batch.Len()+1); err != nil {
		return err
	}
	b.bytes += size
	b.sizer = next
	return nil
}

func (b *diskBuildBatch) flush() error {
	if b.batch.Len() == 0 {
		return nil
	}
	if err := b.db.Apply(&b.batch); err != nil {
		return err
	}
	b.sizer = b.db.WriteBatchSizer()
	b.bytes = 0
	if b.reserveWorkspace == nil {
		b.batch.Reset()
		return nil
	}
	// Reset alone retains the arena and operation backing.
	b.batch = tarp.WriteBatch{}
	return b.admitScratch(b.scratchBytes)
}

// BuildDiskBase builds an immutable base from an admitted, ascending key
// stream. The caller serializes builders and allocates increasing base IDs. A
// failed build leaves an unpublished reserved base; it can never be opened.
func BuildDiskBase(ctx context.Context, db *tarpstorage.SearchDB, base uint64, source DiskSource, documents iter.Seq2[DiskDocument, error], analyzer Analyzer, opts ...IndexOption) error {
	return buildDiskBase(ctx, db, base, source, StaticDiskDocuments(documents), analyzer, nil, false, opts)
}

// BuildDiskBaseWithWorkspace is the bounded production build path. For a
// workspace-capable analyzer, reserve admits the total logical bytes of
// the source's live quote, document preparation, row assembly and queued
// writes. Once those are released, the same reserve admits each verification
// read and footer encoding. Tarp Apply is separate.
// A nil reserve bounds the source and derived work separately. The derived
// ceiling allows one output row alongside preparation and staged writes.
// Custom analyzers without a workspace contract use BuildDiskBase semantics.
func BuildDiskBaseWithWorkspace(ctx context.Context, db *tarpstorage.SearchDB, base uint64, source DiskSource, documents DiskDocumentSource, analyzer Analyzer, reserve func(uint64) error, opts ...IndexOption) error {
	return buildDiskBase(ctx, db, base, source, documents, analyzer, reserve, true, opts)
}

func newDiskMaintenanceReserve(maxDocumentBytes int, rowAssembly uint64, batchOperations int) func(uint64) error {
	limit := diskMaintenanceWorkspaceLimit(maxDocumentBytes, rowAssembly, batchOperations)
	return func(bytes uint64) error {
		if bytes > limit {
			return ErrPreparationScratch
		}
		return nil
	}
}

func diskMaintenanceWorkspaceLimit(maxDocumentBytes int, rowAssembly uint64, batchOperations int) uint64 {
	// One production projection has at most source bytes + 1 fields. Use
	// the existing conservative preparation bound as a ceiling, not a
	// reservation. The batch can be live through any preparation stage.
	fixed := uint64(preparationFixedBytes+preparationPerField+
		diskBatchCopies*diskBuildBatchBytes+diskBatchOpBytes*batchOperations) + rowAssembly
	const perByte = preparationPerInputByte + preparationPerField
	return fixed + perByte*min(uint64(maxDocumentBytes), (math.MaxUint64-fixed)/perByte)
}

func buildDiskBase(ctx context.Context, db *tarpstorage.SearchDB, base uint64, source DiskSource, documents DiskDocumentSource, analyzer Analyzer, reserve func(uint64) error, bounded bool, opts []IndexOption) (err error) {
	if db == nil || base == 0 || !validDiskSource(source) || documents.Read == nil || analyzer == nil {
		return diskInvalid("missing database, source, document stream or Analyzer")
	}
	config := diskSearchConfig(analyzer, nil, opts)
	workspaceAnalyzer, _ := config.analyzer.(analysis.WorkspaceDocumentAnalyzer)
	var consumerReserve func(uint64) error
	if !bounded || workspaceAnalyzer == nil {
		reserve = nil
	} else if reserve == nil {
		// The legal logical key and opaque version widths are independent of
		// searchable text. The reverse key's worst escaping dominates one
		// document row, and neither backing is live during the other's encode.
		consumerReserve = newDiskMaintenanceReserve(config.limits.MaxDocumentBytes, diskEscapedKeyWork(2*diskMaxKeyBytes), diskBuildBatchOperations)
	}
	readDocuments, reserve := documents.withWorkspace(reserve, consumerReserve)
	if readDocuments == nil {
		return diskInvalid("missing document stream")
	}
	if reserve != nil {
		defer func() {
			if reserve == nil {
				return
			}
			if releaseErr := reserve(0); releaseErr != nil {
				err = errors.Join(err, releaseErr)
			}
		}()
	}
	retired, err := readDiskRetiredBaseFloor(ctx, db)
	if err != nil {
		return err
	}
	if base <= retired {
		return diskInvalid("base ID is at or below the retired allocation floor")
	}
	marker := diskKey(base, diskMarker)
	_, err = readDiskAllocationRow(ctx, db, marker, admitDiskBaseMarker)
	if err == nil {
		return diskInvalid("base ID already allocated")
	}
	if !errors.Is(err, tarp.ErrNotFound) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := db.Put(marker, nil); err != nil {
		return err
	}
	footer := diskFooter{Layout: diskLayout, Base: base, Source: source, Positions: config.positions}
	batch := &diskBuildBatch{db: db, sizer: db.WriteBatchSizer(), reserveWorkspace: reserve}
	var workspace *preparationWorkspace
	if reserve != nil {
		workspace = &preparationWorkspace{reserve: batch.admitScratch, analyzer: workspaceAnalyzer}
	}
	if err := writeDiskDocuments(ctx, batch, &footer, config, readDocuments, workspace); err != nil {
		return err
	}
	if err := batch.flush(); err != nil {
		return err
	}
	if err := writeDiskTerms(ctx, batch, &footer, config.limits.MaxLiveTerms); err != nil {
		return err
	}
	for class, stats := range footer.Stats {
		for field, s := range stats {
			var encoded [diskStatsRowMaxBytes]byte
			value := appendDiskNumber(appendDiskNumber(encoded[:0], s.Count), s.Length)
			if err := batch.put(ctx, diskKey(base, diskStatsRow, uint8(class), uint8(field)), value, true); err != nil {
				return err
			}
		}
	}
	if err := batch.flush(); err != nil {
		return err
	}
	footer.Records = batch.records
	if err := footer.validateCapacity(); err != nil {
		return err
	}
	footer.Digest, err = verifyDiskBuild(ctx, db, base, footer.Records, marker, reserve)
	if err != nil {
		return err
	}
	if reserve != nil {
		if err := reserve(diskFooterEncodeBytes); err != nil {
			return err
		}
	}
	value, err := encodeDiskFooter(footer)
	if err != nil {
		return err
	}
	if reserve != nil {
		// Settle before publishing. Only one bounded seal and its fixed
		// key survive into the final Put; no Graph input or batch does.
		release := reserve
		reserve = nil
		if err := release(0); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return db.Put(diskKey(base, diskFooterRow), value)
}

func writeDiskDocuments(ctx context.Context, batch *diskBuildBatch, footer *diskFooter, config *analysisConfig, documents iter.Seq2[DiskDocument, error], workspace *preparationWorkspace) error {
	var previous string
	for input, streamErr := range documents {
		if streamErr != nil {
			return streamErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if input.Key <= previous || len(input.Key) > diskMaxKeyBytes || len(input.Version) > diskMaxKeyBytes || input.Document == nil {
			return diskInvalid("invalid or unordered source document")
		}
		previous = input.Key
		if !expirationLiveAt(input.Expiration, footer.Source.Watermark) {
			continue
		}
		if workspace != nil {
			*workspace = preparationWorkspace{reserve: workspace.reserve, analyzer: workspace.analyzer}
		}
		prepared, _, err := prepareDocumentInWorkspace(config, input.Document, workspace)
		if err != nil {
			return err
		}
		if workspace != nil {
			if err := batch.retainScratch(workspace.prepared); err != nil {
				return err
			}
		}
		if err := writeDiskDocument(ctx, batch, footer, input, prepared, config.limits); err != nil {
			return err
		}
		if workspace != nil {
			if err := batch.retainScratch(0); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func writeDiskDocument(ctx context.Context, batch *diskBuildBatch, footer *diskFooter, input DiskDocument, prepared PreparedDocument, limits SearchAnalysisLimits) error {
	if prepared.postings == 0 {
		return nil
	}
	if footer.Documents == math.MaxUint64 {
		return diskInvalid("document ID exhausted")
	}
	if int64(prepared.postings) > math.MaxInt64-footer.Capacity.Postings || int64(prepared.positionEntries) > math.MaxInt64-footer.Capacity.Positions {
		return diskInvalid("posting or position count exhausted")
	}
	footer.Documents++
	footer.LiveDocuments++
	if !input.Expiration.IsZero() {
		footer.Deadlines++
	}
	footer.Capacity.Postings += int64(prepared.postings)
	footer.Capacity.Positions += int64(prepared.positionEntries)
	if err := limitError(LimitLivePostings, footer.Capacity.Postings, limits.MaxLivePostings); err != nil {
		return err
	}
	if err := limitError(LimitPositionEntries, footer.Capacity.Positions, limits.MaxPositionEntries); err != nil {
		return err
	}
	base, id := footer.Base, footer.Documents
	doc := diskDocValue{key: input.Key, version: input.Version, expiration: input.Expiration}
	for class, data := range prepared.classes {
		doc.lengths[class] = data.fieldLengths
		for field, length := range data.fieldLengths {
			if length == 0 {
				continue
			}
			stats := &footer.Stats[class][field]
			if uint64(length) > math.MaxInt-stats.Length {
				return diskInvalid("corpus length exhausted")
			}
			stats.Count++
			stats.Length += uint64(length)
		}
		for _, term := range data.terms {
			for field, occurrence := range term.fields {
				if occurrence.frequency != 0 {
					doc.terms[class][field]++
				}
			}
			if err := writeDiskOccurrence(ctx, batch, base, id, uint8(class), term); err != nil {
				return err
			}
		}
	}
	if err := batch.putEncoded(ctx, diskKey(base, diskDocIDRow, id), diskDocSize(doc), func(buf []byte) []byte {
		return appendDiskDoc(buf, doc)
	}); err != nil {
		return err
	}
	reverse, err := batch.tupleKey(base, diskDocKeyRow, input.Key)
	if err != nil {
		return err
	}
	var idBuffer [binary.MaxVarintLen64]byte
	if err := batch.put(ctx, reverse, appendDiskNumber(idBuffer[:0], id), true); err != nil {
		return err
	}
	if !input.Expiration.IsZero() {
		if footer.FirstDeadline.IsZero() || input.Expiration.Before(footer.FirstDeadline) {
			footer.FirstDeadline = input.Expiration
		}
		return batch.put(ctx, diskKey(base, diskDeadlineRow, input.Expiration, id), input.Version, true)
	}
	return nil
}

func writeDiskOccurrence(ctx context.Context, batch *diskBuildBatch, base, id uint64, class uint8, term preparedTerm) error {
	var posting diskPosting
	var inline [numDocumentFields][diskInlinePositions]byte
	for field, data := range term.fields {
		posting.frequency[field] = clampTF(data.frequency)
		posting.positions[field] = uint64(len(data.positions))
		if len(data.positions) <= diskInlinePositions && packedPositionSize(data.positions) <= diskInlinePositions {
			posting.inline[field] = appendPackedPositions(inline[field][:0], data.positions)
			continue
		}
		for offset := 0; offset < len(data.positions); offset += diskPositionChunk {
			positions := data.positions[offset:min(offset+diskPositionChunk, len(data.positions))]
			key, err := batch.tupleKey(base, diskPositionRow, class, term.term, id, uint8(field), uint64(offset/diskPositionChunk))
			if err != nil {
				return err
			}
			if err := batch.putEncoded(ctx, key, packedPositionSize(positions), func(buf []byte) []byte {
				return appendPackedPositions(buf, positions)
			}); err != nil {
				return err
			}
		}
	}
	size := diskPostingSize(posting)
	outer := batch.scratchBytes
	if err := batch.retainScratch(outer + uint64(size)); err != nil {
		return err
	}
	defer func() { batch.scratchBytes = outer }()
	value := encodeDiskPosting(make([]byte, 0, size), posting)
	forward, err := batch.tupleKey(base, diskForwardRow, id, class, term.term)
	if err != nil {
		return err
	}
	if err := batch.put(ctx, forward, value, true); err != nil {
		return err
	}
	sorted, err := batch.tupleKey(base, diskInputRow, class, term.term, id)
	if err != nil {
		return err
	}
	return batch.put(ctx, sorted, value, false)
}

type diskTermBuilder struct {
	term       diskInputSuffix
	stats      diskTermValue
	blockFirst uint64
	previous   uint64
	count      int
	block      []byte
}

// A count of up to diskPostingBlockDocs takes at most two varint bytes.
const diskBuildBlockHeaderBytes = 2

func (t *diskTermBuilder) retainedBytes() uint64 {
	return uint64(len(t.term.Term)) + uint64(cap(t.block))
}

func (t *diskTermBuilder) appendPosting(ctx context.Context, batch *diskBuildBatch, base, id uint64, value []byte) error {
	var gapBuffer [binary.MaxVarintLen64]byte
	gap := appendDiskNumber(gapBuffer[:0], id-t.previous)
	size := max(len(t.block), diskBuildBlockHeaderBytes) + len(gap) + len(value)
	if t.count == diskPostingBlockDocs || size > diskPostingBlockSize {
		if err := t.finishBlock(ctx, batch, base); err != nil {
			return err
		}
		gap = appendDiskNumber(gapBuffer[:0], id)
		size = diskBuildBlockHeaderBytes + len(gap) + len(value)
	}
	if size > diskPostingBlockSize {
		return diskInvalid("sorted posting input exceeds block size")
	}
	if size > cap(t.block) {
		capacity := min(diskPostingBlockSize, max(size, 2*cap(t.block)))
		// The input row and old backing are still live during growth.
		if err := batch.admitScratch(batch.scratchBytes + uint64(capacity)); err != nil {
			return err
		}
		grown := make([]byte, max(len(t.block), diskBuildBlockHeaderBytes), capacity)
		copy(grown, t.block)
		batch.scratchBytes += uint64(capacity - cap(t.block))
		t.block = grown
	}
	if t.count == 0 {
		t.blockFirst = id
	}
	t.previous = id
	t.count++
	t.block = append(append(t.block, gap...), value...)
	return nil
}

func (t *diskTermBuilder) finishBlock(ctx context.Context, batch *diskBuildBatch, base uint64) error {
	if t.count == 0 {
		return nil
	}
	start := 0
	if t.count < 1<<7 {
		start = diskBuildBlockHeaderBytes - 1
	}
	binary.PutUvarint(t.block[start:diskBuildBlockHeaderBytes], uint64(t.count))
	key, err := batch.tupleKey(base, diskPostingRow, t.term.Class, t.term.Term, t.blockFirst)
	if err != nil {
		return err
	}
	// WriteBatch copies its inputs before the staging buffer is reused.
	if err := batch.put(ctx, key, t.block[start:], true); err != nil {
		return err
	}
	t.stats.blocks++
	t.count = 0
	t.previous = 0
	t.block = t.block[:diskBuildBlockHeaderBytes]
	return nil
}

func (t *diskTermBuilder) finishTerm(ctx context.Context, batch *diskBuildBatch, base uint64) error {
	if t.stats.documents == 0 {
		return nil
	}
	if err := t.finishBlock(ctx, batch, base); err != nil {
		return err
	}
	key, err := batch.tupleKey(base, diskTermRow, t.term.Class, t.term.Term)
	if err != nil {
		return err
	}
	var value [(2 + numDocumentFields) * binary.MaxVarintLen64]byte
	if err := batch.put(ctx, key, appendDiskTerm(value[:0], t.stats), true); err != nil {
		return err
	}
	t.stats = diskTermValue{}
	return nil
}

func diskBuildRange(ctx context.Context, snap *tarp.Snapshot, prefix []byte, admit func(uint64) error) iter.Seq2[diskAdmittedInput, error] {
	if admit != nil {
		lower, upper := tarp.PrefixRange(prefix)
		return diskAdmittedInputs(ctx, snap, lower, upper, admit)
	}
	return func(yield func(diskAdmittedInput, error) bool) {
		for row, err := range diskRange(ctx, snap, prefix) {
			if !yield(diskAdmittedInput{Entry: row, keyBytes: diskSliceBytes(row.Key)}, err) || err != nil {
				return
			}
		}
	}
}

func writeDiskTerms(ctx context.Context, batch *diskBuildBatch, footer *diskFooter, termLimit int) error {
	base := footer.Base
	snap, err := batch.db.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Close()
	prefix := diskKey(base, diskInputRow)
	var term diskTermBuilder
	var admit func(uint64) error
	if batch.reserveWorkspace != nil {
		admit = batch.admitExtra
	}
	for row, readErr := range diskBuildRange(ctx, snap, prefix, admit) {
		if readErr != nil {
			return readErr
		}
		suffix := row.Key[len(prefix):]
		rowBytes := row.keyBytes + diskSliceBytes(row.Value)
		// An escaped term may need a temporary decoded buffer as well as
		// the string. The previous term is still live until its last Put.
		if err := batch.admitScratch(batch.scratchBytes + rowBytes + 2*uint64(len(suffix))); err != nil {
			return err
		}
		input, err := diskInputCodec.Decode(suffix)
		if err != nil || int(input.Class) >= numTokenClasses || input.Term == "" || input.ID == 0 {
			return diskInvalid("malformed sorted posting input")
		}
		batch.scratchBytes += rowBytes + uint64(len(input.Term))
		if input.Class != term.term.Class || input.Term != term.term.Term {
			if err := term.finishTerm(ctx, batch, base); err != nil {
				return err
			}
			if footer.Capacity.Terms == math.MaxInt64 {
				return diskInvalid("term count exhausted")
			}
			footer.Capacity.Terms++
			if err := limitError(LimitLiveTerms, footer.Capacity.Terms, int64(termLimit)); err != nil {
				return err
			}
			term.term = input
		}
		batch.scratchBytes = term.retainedBytes() + rowBytes
		d := diskDecoder{data: row.Value}
		posting := decodeDiskPosting(&d)
		if !d.success() || input.ID <= term.previous {
			return diskInvalid("unordered posting input")
		}
		if err := term.appendPosting(ctx, batch, base, input.ID, row.Value); err != nil {
			return err
		}
		term.stats.documents++
		for field, frequency := range posting.frequency {
			if frequency != 0 {
				term.stats.df[field]++
			}
		}
		if err := batch.remove(ctx, row.Key); err != nil {
			return err
		}
		batch.scratchBytes = term.retainedBytes()
	}
	if err := term.finishTerm(ctx, batch, base); err != nil {
		return err
	}
	term = diskTermBuilder{}
	return batch.retainScratch(0)
}

func verifyDiskBuild(ctx context.Context, db *tarpstorage.SearchDB, base, expected uint64, marker []byte, reserve func(uint64) error) ([32]byte, error) {
	snap, err := db.Snapshot()
	if err != nil {
		return [32]byte{}, err
	}
	defer snap.Close()
	digest := sha256.New()
	prefix := diskBasePrefix(base)
	var count uint64
	for row, readErr := range diskBuildRange(ctx, snap, prefix, reserve) {
		if readErr != nil {
			return [32]byte{}, readErr
		}
		if bytes.Equal(row.Key, marker) {
			continue
		}
		if len(row.Key) <= len(prefix) || row.Key[len(prefix)] == diskInputRow {
			return [32]byte{}, diskInvalid("unfinished index staging rows")
		}
		var framing [20]byte
		header := appendDiskNumber(framing[:0], uint64(len(row.Key)))
		header = appendDiskNumber(header, uint64(len(row.Value)))
		digest.Write(header)
		digest.Write(row.Key)
		digest.Write(row.Value)
		count++
	}
	if count != expected {
		return [32]byte{}, fmt.Errorf("%w: built %d rows, verified %d", ErrDiskIndex, expected, count)
	}
	return [32]byte(digest.Sum(nil)), nil
}

// BaseID returns the immutable identity selected in the Graph store.
func (idx *DiskIndex) BaseID() uint64 { return idx.base }

// Source returns the graph cut certified by the base's commit footer.
func (idx *DiskIndex) Source() DiskSource { return idx.footer.Source }

// NextDeadline returns the first finite expiry represented in the fixed base.
func (idx *DiskIndex) NextDeadline() time.Time { return idx.footer.FirstDeadline }

func readDiskRetiredBaseFloor(ctx context.Context, db *tarpstorage.SearchDB) (uint64, error) {
	raw, err := readDiskAllocationRow(ctx, db, diskRetiredBaseFloorKey, func(width int64) error {
		if width != 8 {
			return diskInvalid("malformed retired base allocation floor")
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(raw), nil
}

func readDiskAllocationRow(ctx context.Context, db *tarpstorage.SearchDB, key []byte, admit func(int64) error) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snap, err := db.Snapshot()
	if err != nil {
		return nil, err
	}
	defer func() { _ = snap.Close() }()
	return tarpstorage.SearchRecords.Read(ctx, snap, key, admit)
}

func admitDiskBaseMarker(width int64) error {
	// Layout 3 reserved a base with an empty value; older retirement left
	// a one-byte terminal marker. Neither form carries a payload.
	if width > 1 {
		return diskInvalid("malformed base allocation marker")
	}
	return nil
}

// RetireDiskBase removes an unpublished or superseded base in bounded Tarp
// batches. The caller serializes base writers and has stopped selecting the
// base for new readers. A query already holding a Snapshot keeps its old view.
// Repeating retirement after cancellation is safe. A single durable floor
// prevents reuse of retired IDs without keeping a marker for each base.
func RetireDiskBase(ctx context.Context, db *tarpstorage.SearchDB, base uint64) error {
	if db == nil || base == 0 {
		return diskInvalid("missing database or base")
	}
	marker := diskKey(base, diskMarker)
	_, err := readDiskAllocationRow(ctx, db, marker, admitDiskBaseMarker)
	if errors.Is(err, tarp.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	retired, err := readDiskRetiredBaseFloor(ctx, db)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := db.Delete(diskKey(base, diskFooterRow)); err != nil && !errors.Is(err, tarp.ErrNotFound) {
		return err
	}
	lower, upper := tarp.PrefixRange(diskBasePrefix(base))
	var batch tarp.WriteBatch
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		snap, err := db.Snapshot()
		if err != nil {
			return err
		}
		done, err := collectDiskRetirementPage(ctx, snap, db.WriteBatchSizer(), lower, upper, marker, &batch)
		// Do not pin a root across Apply: it would defer reuse of pages
		// replaced by this and every later batch, even without a reader.
		if err := errors.Join(err, snap.Close()); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if batch.Len() != 0 {
			if err := db.Apply(&batch); err != nil {
				return err
			}
		}
		if done {
			return finishDiskRetirement(ctx, db, retired, base)
		}
		batch.Reset()
	}
}

var errDiskRetirementPageFull = errors.New("search: disk retirement page full")

func collectDiskRetirementPage(ctx context.Context, snap *tarp.Snapshot, sizer tarp.WriteBatchSizer,
	lower, upper, marker []byte, batch *tarp.WriteBatch,
) (bool, error) {
	var used int
	var next tarp.WriteBatchSizer
	admit := func(width int) error {
		next = sizer
		if err := next.Add(uint64(width), 0); err != nil {
			var limit *tarp.BatchLimitError
			if batch.Len() > 0 && errors.As(err, &limit) &&
				(limit.Kind == tarp.BatchRecordBytesLimit || limit.Kind == tarp.BatchInputCountLimit) {
				return errDiskRetirementPageFull
			}
			return err
		}
		if batch.Len() > 0 && width > diskBuildBatchBytes-used {
			return errDiskRetirementPageFull
		}
		return nil
	}
	for key, err := range tarpstorage.SearchRecords.Keys(ctx, snap, lower, upper, admit) {
		if err == errDiskRetirementPageFull {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !bytes.Equal(key, marker) {
			batch.Delete(key)
			sizer = next
			used += len(key)
		}
	}
	return true, nil
}

func finishDiskRetirement(ctx context.Context, db *tarpstorage.SearchDB, retired uint64, bases ...uint64) error {
	// Until this atomic handoff, the marker lets a new attempt find and
	// finish the retirement. After it, the floor owns the ID reservation.
	var finish tarp.WriteBatch
	floor := retired
	for _, base := range bases {
		floor = max(floor, base)
		finish.Delete(diskKey(base, diskMarker))
	}
	if floor > retired {
		finish.Put(diskRetiredBaseFloorKey, binary.BigEndian.AppendUint64(nil, floor))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return db.Apply(&finish)
}

// SweepDiskBase retires one base with remaining rows or a run of up to 64
// marker-only bases and returns the last retired ID. The caller serializes
// derived writers and supplies all selected and otherwise protected IDs.
func SweepDiskBase(ctx context.Context, db *tarpstorage.SearchDB, base uint64, protected ...uint64) (uint64, error) {
	if db == nil || base == 0 {
		return 0, diskInvalid("missing database or base")
	}
	if slices.Contains(protected, base) {
		return 0, diskInvalid("cannot retire a protected base")
	}
	sizer := db.WriteBatchSizer()
	// Reserve room for the floor in the same commit.
	if err := sizer.Add(uint64(len(diskRetiredBaseFloorKey)), 8); err != nil {
		return 0, err
	}
	var markers [64]uint64
	n := 0
	err := visitDiskBaseKeys(ctx, db, base, func(id uint64, key []byte) bool {
		// A second row for this ID requires ordinary retirement.
		if n > 0 && markers[n-1] == id {
			n--
			return false
		}
		if n == len(markers) || (n == 0 && id != base) ||
			slices.Contains(protected, id) || !bytes.Equal(key, diskKey(id, diskMarker)) ||
			sizer.Add(uint64(len(key)), 0) != nil {
			return false
		}
		markers[n] = id
		n++
		return true
	})
	if err != nil {
		return 0, err
	}
	if n == 0 {
		if err := RetireDiskBase(ctx, db, base); err != nil {
			return 0, err
		}
		return base, nil
	}
	retired, err := readDiskRetiredBaseFloor(ctx, db)
	if err != nil {
		return 0, err
	}
	if err := finishDiskRetirement(ctx, db, retired, markers[:n]...); err != nil {
		return 0, err
	}
	return markers[n-1], nil
}

// NextDiskBase seeks to the first non-retired base after the supplied ID.
// The caller serializes derived writers and proves an ID is unselected
// before retiring it.
func NextDiskBase(ctx context.Context, db *tarpstorage.SearchDB, after uint64) (uint64, error) {
	if after == math.MaxUint64 {
		return 0, nil
	}
	var id uint64
	err := visitDiskBaseKeys(ctx, db, after+1, func(base uint64, _ []byte) bool {
		id = base
		return false
	})
	return id, err
}

func visitDiskBaseKeys(ctx context.Context, db *tarpstorage.SearchDB, first uint64, visit func(uint64, []byte) bool) error {
	snap, err := db.Snapshot()
	if err != nil {
		return err
	}
	defer func() { _ = snap.Close() }()
	lower := diskBasePrefix(first)
	domain := lower[:len(lower)-8]
	_, upper := tarp.PrefixRange(domain)
	for key, err := range tarpstorage.SearchRecords.Keys(ctx, snap, lower, upper, nil) {
		if err != nil {
			return err
		}
		if len(key) <= len(lower) || !bytes.HasPrefix(key, domain) {
			return diskInvalid("malformed base key")
		}
		if !visit(binary.BigEndian.Uint64(key[len(domain):len(lower)]), key) {
			break
		}
	}
	return nil
}
