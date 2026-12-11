package search

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"math/bits"
	"strings"
	"time"

	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// DiskSource identifies the authoritative graph and the exact cut from which
// an immutable index was built. Fingerprint covers analysis, projection and
// scoring configuration. Watermark is the fixed liveness instant of this base.
type DiskSource struct {
	Store       string
	Corpus      string
	Fingerprint string
	Epoch       uint64
	Sequence    uint64
	Digest      [32]byte
	Watermark   time.Time
}

// DiskDocument is one accepted graph Vertex at the supplied source cut.
// Version is opaque to search. The stream is in strictly ascending Key order.
type DiskDocument struct {
	Key        string
	Version    []byte
	Expiration time.Time
	Document   Document
}

// DiskDocumentSource streams documents with an optional absolute quote for
// source-owned work. The declared ceiling comes from the source's own input
// limits. A quote stays live across yield and is released on iterator exit.
type DiskDocumentSource struct {
	Read              func(reserve func(uint64) error) iter.Seq2[DiskDocument, error]
	MaxWorkspaceBytes uint64
}

// StaticDiskDocuments adapts input already owned by the caller.
func StaticDiskDocuments(documents iter.Seq2[DiskDocument, error]) DiskDocumentSource {
	if documents == nil {
		return DiskDocumentSource{}
	}
	return DiskDocumentSource{Read: func(func(uint64) error) iter.Seq2[DiskDocument, error] { return documents }}
}

func (source DiskDocumentSource) withWorkspace(shared, consumerReserve func(uint64) error) (iter.Seq2[DiskDocument, error], func(uint64) error) {
	if source.Read == nil {
		if shared != nil {
			return nil, shared
		}
		return nil, consumerReserve
	}
	if shared == nil && consumerReserve == nil {
		return source.Read(nil), nil
	}
	work := diskDocumentWorkspace{shared: shared, consumerReserve: consumerReserve}
	return work.documents(source), work.quoteConsumer
}

type diskDocumentWorkspace struct {
	shared, consumerReserve func(uint64) error
	sourceBytes, consumer   uint64
}

func (w *diskDocumentWorkspace) admit(input, consumer uint64) error {
	if input > math.MaxUint64-consumer {
		return ErrPreparationScratch
	}
	if w.shared != nil {
		return w.shared(input + consumer)
	}
	// Native Graph rows may be wider than their searchable text. The
	// default has fixed input partitions and the original derived limit.
	return w.consumerReserve(consumer)
}

func (w *diskDocumentWorkspace) quoteConsumer(bytes uint64) error {
	if err := w.admit(w.sourceBytes, bytes); err != nil {
		return err
	}
	w.consumer = bytes
	return nil
}

func (w *diskDocumentWorkspace) documents(source DiskDocumentSource) iter.Seq2[DiskDocument, error] {
	if source.Read == nil {
		return nil
	}
	return func(yield func(DiskDocument, error) bool) {
		var input uint64
		defer func() { w.sourceBytes -= input }()
		stream := source.Read(func(bytes uint64) error {
			other := w.sourceBytes - input
			if bytes > source.MaxWorkspaceBytes || bytes > math.MaxUint64-other {
				return ErrPreparationScratch
			}
			if bytes != 0 {
				if err := w.admit(other+bytes, w.consumer); err != nil {
					return err
				}
			}
			w.sourceBytes, input = other+bytes, bytes
			return nil
		})
		if stream == nil {
			yield(DiskDocument{}, diskInvalid("missing document stream"))
			return
		}
		stream(yield)
	}
}

// ErrDiskIndex identifies missing, incompatible, or invalid immutable index data.
var ErrDiskIndex = errors.New("search: invalid disk index")

// DiskIndex is a read-only fixed-cut index. The caller owns the database and
// must keep the base reachable for as long as this handle can start queries.
type DiskIndex struct {
	db      *tarpstorage.SearchDB
	base    uint64
	footer  diskFooter
	config  *analysisConfig
	seal    []byte
	readers chan struct{}
}

const (
	diskDomain uint8 = 0xc4
	diskLayout uint8 = 3
	diskMarker uint8 = iota + 1
	diskFooterRow
	diskDocIDRow
	diskDocKeyRow
	diskForwardRow
	diskPositionRow
	diskDeadlineRow
	diskStatsRow
	diskTermRow
	diskPostingRow
	diskInputRow
)

const (
	diskPostingBlockDocs = 256
	diskPostingBlockSize = 16 << 10
	diskInlinePositions  = 64
	diskPositionChunk    = 1024
	diskMaxKeyBytes      = 1 << 20
	diskMaxFooterBytes   = 16 << 10
	diskStatsRowMaxBytes = 2 * binary.MaxVarintLen64
	diskTimeBytes        = 12 // Tarp ordered seconds and nanoseconds
)

type diskFieldStats struct {
	Count  uint64
	Length uint64
}

type diskFooter struct {
	Layout        uint8
	Base          uint64
	Source        DiskSource
	Positions     bool
	Documents     uint64 // document ID high-water mark
	LiveDocuments uint64
	Deadlines     uint64
	Records       uint64
	Digest        [32]byte
	Stats         [numTokenClasses][numDocumentFields]diskFieldStats
	FirstDeadline time.Time
	Capacity      diskCapacity
}

type diskDocValue struct {
	key        string
	version    []byte
	expiration time.Time
	lengths    [numTokenClasses][numDocumentFields]int
	terms      [numTokenClasses][numDocumentFields]int
}

type diskTermValue struct {
	documents uint64
	blocks    uint64
	df        [numDocumentFields]int
}

type diskPosting struct {
	id        uint64
	frequency [numDocumentFields]uint16
	positions [numDocumentFields]uint64
	inline    [numDocumentFields][]byte
	overlay   *[numDocumentFields][]uint64
}

func diskKey(base uint64, family uint8, suffix ...any) []byte {
	fields := append([]any{diskDomain, diskLayout, base, family}, suffix...)
	key, err := tarp.EncodeOrderedTuplePrefix(fields...)
	if err != nil {
		panic(err) // every internal suffix is a fixed, supported key type
	}
	return key
}

func diskKeySuffixWork(suffix []any) uint64 {
	var escaped int
	for _, field := range suffix {
		switch text := field.(type) {
		case string:
			escaped += len(text) + strings.Count(text, "\x00")
		case []byte:
			escaped += len(text) + bytes.Count(text, []byte{0})
		}
	}
	return diskEscapedKeyWork(escaped)
}

func diskBasePrefix(base uint64) []byte {
	key, err := tarp.EncodeOrderedTuplePrefix(diskDomain, diskLayout, base)
	if err != nil {
		panic(err)
	}
	return key
}

func diskRange(ctx context.Context, snap *tarp.Snapshot, prefix []byte) iter.Seq2[tarp.Entry, error] {
	lower, upper := tarp.PrefixRange(prefix)
	return tarpstorage.SearchRecords.Scan(ctx, snap, lower, upper)
}

type diskAdmittedInput struct {
	tarp.Entry
	keyBytes uint64 // scan bounds and owned row key, excluding ended read scratch
}

func diskAdmittedInputs(ctx context.Context, snap *tarp.Snapshot, lower, upper []byte, admit func(uint64) error, opts ...tarp.ScanOption) iter.Seq2[diskAdmittedInput, error] {
	return func(yield func(diskAdmittedInput, error) bool) {
		bounds := diskSliceBytes(lower) + diskSliceBytes(upper) + uint64(len(lower)+len(upper))
		if err := admit(bounds); err != nil {
			yield(diskAdmittedInput{}, err)
			return
		}
		keys := tarpstorage.SearchRecords.Keys(ctx, snap, lower, upper, func(width int) error {
			// Cover key reconstruction and the lookup that precedes value admission.
			return admit(bounds + 2*uint64(width))
		}, opts...)
		for key, err := range keys {
			if err != nil {
				yield(diskAdmittedInput{}, err)
				return
			}
			keyBytes := bounds + diskSliceBytes(key)
			value, err := tarpstorage.SearchRecords.Verify(ctx, snap, key, func(width int64) error {
				// The read holds the lookup string and may verify a separate DATA key.
				return admit(keyBytes + 2*uint64(len(key)) + 2*uint64(width))
			})
			if errors.Is(err, tarp.ErrNotFound) {
				err = diskInvalid("missing input row from the pinned index")
			}
			if err != nil {
				yield(diskAdmittedInput{}, err)
				return
			}
			if !yield(diskAdmittedInput{Entry: tarp.Entry{Key: key, Value: value}, keyBytes: keyBytes}, nil) {
				return
			}
		}
	}
}

func diskInvalid(detail string) error { return fmt.Errorf("%w: %s", ErrDiskIndex, detail) }

func validDiskSource(source DiskSource) bool {
	return source.Store != "" && len(source.Store) <= 512 &&
		source.Corpus != "" && len(source.Corpus) <= 512 &&
		source.Fingerprint != "" && len(source.Fingerprint) <= 512 &&
		source.Epoch != 0 && !source.Watermark.IsZero()
}

func sameDiskSource(a, b DiskSource) bool {
	return a.Store == b.Store && a.Corpus == b.Corpus && a.Fingerprint == b.Fingerprint &&
		a.Epoch == b.Epoch && a.Sequence == b.Sequence && a.Digest == b.Digest && a.Watermark.Equal(b.Watermark)
}

func diskSearchConfig(analyzer Analyzer, scorer Scorer, opts []IndexOption) *analysisConfig {
	config := newIndexConfig(analyzer, scorer, opts).analysisConfig
	if config.limits.MaxDocumentBytes <= 0 {
		config.limits.MaxDocumentBytes = diskMaxKeyBytes
	}
	if config.limits.MaxDocumentTokens <= 0 {
		config.limits.MaxDocumentTokens = 250_000
	}
	if config.limits.MaxDocumentTerms <= 0 {
		config.limits.MaxDocumentTerms = 100_000
	}
	return &config
}

// Three source strings of at most 512 bytes can escape to 9,216 bytes.
// The remaining scalar fields, digests and fixed arrays fit in the rest of
// the footer limit. Allow the growing JSON buffer and its returned copy.
const diskFooterEncodeBytes = 3 * diskMaxFooterBytes

func encodeDiskFooter(footer diskFooter) ([]byte, error) {
	value, err := json.Marshal(footer)
	if err != nil {
		return nil, err
	}
	if len(value) > diskMaxFooterBytes {
		return nil, diskInvalid("commit footer exceeds size limit")
	}
	return value, nil
}

var errDiskFooterWidth = diskInvalid("incompatible commit footer")

// The fixed footer read allowance covers one bounded value plus the fixed
// tuple key and read copies. Query and admission discard this comparison
// copy; Open keeps it as the seal.
func readDiskFooter(ctx context.Context, snap *tarp.Snapshot, key []byte) ([]byte, error) {
	return tarpstorage.SearchRecords.Read(ctx, snap, key, func(width int64) error {
		if width > diskMaxFooterBytes {
			return errDiskFooterWidth
		}
		return nil
	})
}

// OpenDiskIndex opens a completed base at an exact source cut. Query snapshots
// independently verify the chosen footer before reading other rows.
func OpenDiskIndex(ctx context.Context, db *tarpstorage.SearchDB, base uint64, source DiskSource, analyzer Analyzer, scorer Scorer, opts ...IndexOption) (*DiskIndex, error) {
	if db == nil || analyzer == nil || base == 0 || !validDiskSource(source) {
		return nil, diskInvalid("missing database, Analyzer, base or source")
	}
	config := diskSearchConfig(analyzer, scorer, opts)
	snap, err := db.Snapshot()
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	value, err := readDiskFooter(ctx, snap, diskKey(base, diskFooterRow))
	if errors.Is(err, tarp.ErrNotFound) {
		return nil, diskInvalid("missing commit footer")
	}
	if err != nil {
		return nil, err
	}
	var footer diskFooter
	if json.Unmarshal(value, &footer) != nil ||
		footer.Layout != diskLayout || footer.Base != base || !sameDiskSource(footer.Source, source) ||
		footer.Positions != config.positions || footer.Digest == ([32]byte{}) ||
		(!footer.FirstDeadline.IsZero() && !footer.FirstDeadline.After(source.Watermark)) {
		return nil, diskInvalid("incompatible commit footer")
	}
	if err := footer.validateCapacity(); err != nil {
		return nil, err
	}
	for class, fields := range footer.Stats {
		for fieldID, field := range fields {
			if field.Count > footer.LiveDocuments || field.Length > math.MaxInt || field.Length < field.Count ||
				(field.Count == 0) != (field.Length == 0) {
				return nil, diskInvalid("invalid corpus statistics")
			}
			value, err := tarpstorage.SearchRecords.Read(ctx, snap, diskKey(base, diskStatsRow, uint8(class), uint8(fieldID)), func(bytes int64) error {
				// Even a noncanonical encoding of two uint64 varints fits.
				if bytes < 2 || bytes > diskStatsRowMaxBytes {
					return diskInvalid("statistics disagree with commit footer")
				}
				return nil
			})
			if errors.Is(err, tarp.ErrNotFound) {
				return nil, diskInvalid("missing corpus statistics")
			}
			if err != nil {
				return nil, err
			}
			d := diskDecoder{data: value}
			if (diskFieldStats{Count: d.number(), Length: d.number()}) != field || !d.success() {
				return nil, diskInvalid("statistics disagree with commit footer")
			}
		}
	}
	return &DiskIndex{db: db, base: base, footer: footer, config: config, seal: value, readers: make(chan struct{}, 32)}, nil
}

func appendDiskNumber(buf []byte, value uint64) []byte { return binary.AppendUvarint(buf, value) }

func diskNumberSize(value uint64) int { return max(1, (bits.Len64(value)+6)/7) }

func appendDiskBytes(buf, data []byte) []byte {
	return append(appendDiskNumber(buf, uint64(len(data))), data...)
}

type diskDecoder struct {
	data []byte
	bad  bool
}

func (d *diskDecoder) number() uint64 {
	value, n := binary.Uvarint(d.data)
	if n <= 0 {
		d.bad = true
		return 0
	}
	d.data = d.data[n:]
	return value
}

func (d *diskDecoder) bytes(limit int) []byte {
	n := d.number()
	if n > uint64(limit) || n > uint64(len(d.data)) {
		d.bad = true
		return nil
	}
	value := d.data[:int(n)]
	d.data = d.data[int(n):]
	return value
}

func (d *diskDecoder) success() bool { return !d.bad && len(d.data) == 0 }

func diskDocSize(doc diskDocValue) int {
	size := diskNumberSize(uint64(len(doc.key))) + len(doc.key) +
		diskNumberSize(uint64(len(doc.version))) + len(doc.version) + 1
	if !doc.expiration.IsZero() {
		size += diskTimeBytes
	}
	for class, lengths := range doc.lengths {
		for field, length := range lengths {
			size += diskNumberSize(uint64(length)) + diskNumberSize(uint64(doc.terms[class][field]))
		}
	}
	return size
}

func appendDiskDoc(buf []byte, doc diskDocValue) []byte {
	buf = append(appendDiskNumber(buf, uint64(len(doc.key))), doc.key...)
	buf = appendDiskBytes(buf, doc.version)
	if doc.expiration.IsZero() {
		buf = appendDiskBytes(buf, nil)
	} else {
		expiry, err := (tarp.OrderedTimeCodec{}).Encode(doc.expiration)
		if err != nil {
			panic(err)
		}
		buf = appendDiskBytes(buf, expiry)
	}
	for class, lengths := range doc.lengths {
		for field, size := range lengths {
			buf = appendDiskNumber(buf, uint64(size))
			buf = appendDiskNumber(buf, uint64(doc.terms[class][field]))
		}
	}
	return buf
}

// decodeDiskDocWithinPrefix validates the full row and keeps the logical key
// only when it can match the prefix. Empty key then means a valid filtered row.
func decodeDiskDocWithinPrefix(value []byte, keyPrefix string) (diskDocValue, error) {
	doc, key, err := decodeDiskDoc(value)
	if err == nil && len(key) >= len(keyPrefix) && string(key[:len(keyPrefix)]) == keyPrefix {
		doc.key = string(key)
	}
	return doc, err
}

// decodeDiskDoc borrows the key and version from the encoded row.
func decodeDiskDoc(value []byte) (diskDocValue, []byte, error) {
	d := diskDecoder{data: value}
	key := d.bytes(diskMaxKeyBytes)
	doc := diskDocValue{version: d.bytes(diskMaxKeyBytes)}
	if expiry := d.bytes(diskTimeBytes); len(expiry) != 0 {
		var err error
		doc.expiration, err = (tarp.OrderedTimeCodec{}).Decode(expiry)
		if err != nil || doc.expiration.IsZero() {
			return diskDocValue{}, nil, diskInvalid("invalid document expiry")
		}
	}
	for class := range doc.lengths {
		for field := range doc.lengths[class] {
			n, terms := d.number(), d.number()
			if n > math.MaxInt || terms > n || (terms == 0) != (n == 0) {
				return diskDocValue{}, nil, diskInvalid("invalid document length or term count")
			}
			doc.lengths[class][field], doc.terms[class][field] = int(n), int(terms)
		}
	}
	if !d.success() || len(key) == 0 {
		return diskDocValue{}, nil, diskInvalid("malformed document row")
	}
	return doc, key, nil
}

func appendDiskTerm(buf []byte, term diskTermValue) []byte {
	buf = appendDiskNumber(buf, term.documents)
	buf = appendDiskNumber(buf, term.blocks)
	for _, df := range term.df {
		buf = appendDiskNumber(buf, uint64(df))
	}
	return buf
}

func decodeDiskTerm(value []byte) (diskTermValue, error) {
	d := diskDecoder{data: value}
	t := diskTermValue{documents: d.number(), blocks: d.number()}
	var populated bool
	for field := range t.df {
		n := d.number()
		if n > t.documents || n > math.MaxInt {
			return diskTermValue{}, diskInvalid("invalid document frequency")
		}
		t.df[field] = int(n)
		populated = populated || n != 0
	}
	if !d.success() || !populated || t.blocks == 0 || t.documents < t.blocks ||
		(t.documents-1)/diskPostingBlockDocs >= t.blocks {
		return diskTermValue{}, diskInvalid("malformed term row")
	}
	return t, nil
}

func encodeDiskPosting(buf []byte, p diskPosting) []byte {
	for field, frequency := range p.frequency {
		buf = appendDiskNumber(buf, uint64(frequency))
		buf = appendDiskNumber(buf, p.positions[field])
		buf = appendDiskBytes(buf, p.inline[field])
	}
	return buf
}

func diskPostingSize(p diskPosting) int {
	var size int
	for field, frequency := range p.frequency {
		inline := len(p.inline[field])
		size += diskNumberSize(uint64(frequency)) + diskNumberSize(p.positions[field]) + diskNumberSize(uint64(inline)) + inline
	}
	return size
}

func decodeDiskPosting(d *diskDecoder) diskPosting {
	var p diskPosting
	var present bool
	for field := range p.frequency {
		frequency, positions := d.number(), d.number()
		inline := d.bytes(diskInlinePositions)
		if frequency > math.MaxUint16 || positions > math.MaxInt ||
			(positions != 0 && uint64(clampTF(int(positions))) != frequency) ||
			(len(inline) != 0 && (positions == 0 || positions > uint64(len(inline)))) {
			d.bad = true
		}
		p.frequency[field] = uint16(frequency)
		p.positions[field] = positions
		p.inline[field] = inline
		present = present || frequency != 0
	}
	d.bad = d.bad || !present
	return p
}

func diskNumberKey(key, prefix []byte) (uint64, error) {
	if len(key) != len(prefix)+8 || !bytes.HasPrefix(key, prefix) {
		return 0, diskInvalid("invalid document key suffix")
	}
	result := binary.BigEndian.Uint64(key[len(prefix):])
	if result == 0 {
		return 0, diskInvalid("zero document ID")
	}
	return result, nil
}
