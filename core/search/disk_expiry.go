package search

import (
	"bytes"
	"encoding/binary"
	"errors"
	"iter"
	"math"

	"github.com/anaregdesign/tarp"
)

const diskQueryOverlayBytes = 8 << 20

var diskForwardCodec = mustDiskOrderedCodec[struct {
	Class uint8
	Term  string
}]()

func decodeDiskForwardToken(encoded []byte) (Token, error) {
	suffix, err := diskForwardCodec.Decode(encoded)
	if err != nil || int(suffix.Class) >= numTokenClasses || suffix.Term == "" {
		return Token{}, diskInvalid("malformed forward term reference")
	}
	return Token{Class: TokenClass(suffix.Class), Term: suffix.Term}, nil
}

type diskQueryOverlay struct {
	excluded         map[uint64]struct{}
	removedDF        map[Token][numDocumentFields]int
	addedDocs        map[uint64]diskDocValue
	addedKeys        map[string]struct{} // borrowed key identities for ranked ownership
	terms            map[Token]*diskOverlayTerm
	bytes            int
	positionBytes    int // position slices transferred from metered preparation
	removedDeadlines uint64
	expiredDocuments uint64
}

func (q *diskQuery) overlayInputRows(lower, upper []byte) iter.Seq2[tarp.Entry, error] {
	if q.reserveWorkspace == nil {
		return q.snap.ScanRange(q.work.ctx, lower, upper)
	}
	return func(yield func(tarp.Entry, error) bool) {
		outer := q.overlayReadBytes
		for row, err := range diskAdmittedInputs(q.work.ctx, q.snap, lower, upper, q.admitWorkspace) {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			q.overlayReadBytes = outer + row.keyBytes + diskSliceBytes(row.Value)
			more := yield(row.Entry, nil)
			q.overlayReadBytes = outer
			if !more {
				return
			}
		}
	}
}

func (q *diskQuery) readOverlayValue(key []byte) ([]byte, error) {
	if q.reserveWorkspace == nil {
		return q.read(key)
	}
	if err := q.work.visit(WorkDiskReadBytes, int64(len(key))); err != nil {
		return nil, err
	}
	keyBytes := diskSliceBytes(key) + uint64(len(key))
	if err := q.admitWorkspace(keyBytes); err != nil {
		return nil, err
	}
	value, err := q.snap.GetContextWithAdmission(q.work.ctx, key, func(width int64) error {
		return q.admitWorkspace(keyBytes + uint64(len(key)) + 2*uint64(width))
	})
	if err != nil {
		return nil, err
	}
	if err := q.work.visit(WorkDiskReadBytes, int64(len(value))); err != nil {
		return nil, err
	}
	return value, nil
}

func (q *diskQuery) applyDueDeadlines() error {
	first := q.index.footer.FirstDeadline
	if first.IsZero() || first.After(q.now) {
		return nil
	}
	if err := q.admitWorkspace(diskTupleKeyWork("")); err != nil {
		return err
	}
	prefix := diskKey(q.index.base, diskDeadlineRow)
	_, upper := tarp.PrefixRange(diskKey(q.index.base, diskDeadlineRow, q.now))
	seenDeadline := false
	for row, err := range q.overlayInputRows(prefix, upper) {
		if err != nil {
			return err
		}
		if err := q.work.visit(WorkExpirationVisits, 1); err != nil {
			return err
		}
		if err := q.work.visit(WorkDiskReadBytes, int64(len(row.Key)+len(row.Value))); err != nil {
			return err
		}
		if len(row.Key) != len(prefix)+20 {
			return diskInvalid("malformed expiry key")
		}
		at, err := (tarp.OrderedTimeCodec{}).Decode(row.Key[len(prefix) : len(prefix)+12])
		if err != nil || at.After(q.now) || !at.After(q.index.footer.Source.Watermark) ||
			(!seenDeadline && !at.Equal(first)) {
			return diskInvalid("expiry key contradicts the source cut")
		}
		seenDeadline = true
		id := binary.BigEndian.Uint64(row.Key[len(prefix)+12:])
		if id == 0 || id > q.index.footer.Documents {
			return diskInvalid("expiry references an unknown document")
		}

		if err := q.excludeStoredDocument(id, func(doc diskDocValue, _ []byte) error {
			if !at.Equal(doc.expiration) || !bytes.Equal(row.Value, doc.version) {
				return diskInvalid("expiry does not match its document")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if !seenDeadline {
		return diskInvalid("missing due expiry rows")
	}
	return q.work.check()
}

func (q *diskQuery) excludeStoredDocument(id uint64, verify func(diskDocValue, []byte) error) error {
	if q.docLookupKey == nil {
		if err := q.admitWorkspace(diskTupleKeyWork("")); err != nil {
			return err
		}
	}
	key := q.documentLookupKey(id)
	value, err := q.readOverlayValue(key)
	if errors.Is(err, tarp.ErrNotFound) {
		return diskInvalid("missing published index row")
	}
	if err != nil {
		return err
	}
	doc, storedKey, err := decodeDiskDoc(value)
	if err != nil {
		return err
	}
	if err := verify(doc, storedKey); err != nil {
		return err
	}
	outer := q.overlayReadBytes
	q.overlayReadBytes += diskSliceBytes(key) + diskSliceBytes(value)
	err = q.excludeDocument(id, doc)
	q.overlayReadBytes = outer
	return err
}

func (o *diskQueryOverlay) initRemovals() {
	if o.excluded == nil {
		o.excluded = make(map[uint64]struct{})
		o.removedDF = make(map[Token][numDocumentFields]int)
	}
}

func (q *diskQuery) reserveOverlay(size int) error {
	if size < 0 || size > diskQueryOverlayBytes-q.overlay.bytes {
		return &BudgetExceededError{Kind: WorkDiskReadBytes, Limit: diskQueryOverlayBytes}
	}
	q.overlay.bytes += size
	return q.admitWorkspace(0)
}

func (q *diskQuery) excludeDocument(id uint64, doc diskDocValue) error {
	if _, excluded := q.overlay.excluded[id]; excluded {
		return nil
	}
	if err := q.reserveOverlay(16); err != nil {
		return err
	}
	q.overlay.initRemovals()
	if err := q.subtractDocument(id, doc); err != nil {
		return err
	}
	q.overlay.excluded[id] = struct{}{}
	if !doc.expiration.IsZero() {
		q.overlay.removedDeadlines++
		if !doc.expiration.After(q.now) {
			q.overlay.expiredDocuments++
		}
	}
	return nil
}

// subtractDocument removes a base document's score contribution. Forward rows
// give exact field membership even when a term occurs in several field instances.
func (q *diskQuery) subtractDocument(id uint64, doc diskDocValue) error {
	for class, lengths := range doc.lengths {
		for field, length := range lengths {
			if length == 0 {
				continue
			}
			stats := &q.stats[class][field]
			if stats.Count == 0 || uint64(length) > stats.Length {
				return diskInvalid("expired document contradicts corpus statistics")
			}
			stats.Count--
			stats.Length -= uint64(length)
			if (stats.Count == 0) != (stats.Length == 0) {
				return diskInvalid("invalid remaining corpus statistics")
			}
		}
	}
	if err := q.admitWorkspace(diskTupleKeyWork("")); err != nil {
		return err
	}
	prefix, upper := tarp.PrefixRange(diskKey(q.index.base, diskForwardRow, id))
	var seen [numTokenClasses][numDocumentFields]int
	var terms [numTokenClasses][numDocumentFields]int
	for row, err := range q.overlayInputRows(prefix, upper) {
		if err != nil {
			return err
		}
		if err := q.work.visit(WorkDiskReadBytes, int64(len(row.Key)+len(row.Value))); err != nil {
			return err
		}
		encoded := row.Key[len(prefix):]
		// An escaped term may allocate both a decoded buffer and a string.
		if err := q.admitWorkspace(2 * uint64(len(encoded))); err != nil {
			return err
		}
		token, err := decodeDiskForwardToken(encoded)
		if err != nil {
			return err
		}
		d := diskDecoder{data: row.Value}
		posting := decodeDiskPosting(&d)
		if !d.success() {
			return diskInvalid("malformed forward posting")
		}
		counts, known := q.overlay.removedDF[token]
		if !known {
			// Move the decoded string into the map's quote, not both owners'.
			if err := q.reserveOverlay(len(token.Term) + 64); err != nil {
				return err
			}
		}
		for field, frequency := range posting.frequency {
			if frequency == 0 {
				continue
			}
			if err := q.work.visit(WorkPostingVisits, 1); err != nil {
				return err
			}
			if int(frequency) > doc.lengths[token.Class][field]-seen[token.Class][field] || counts[field] == math.MaxInt {
				return diskInvalid("expired posting contradicts document metadata")
			}
			if err := q.capacity.removePosting(posting.positions[field]); err != nil {
				return err
			}
			seen[token.Class][field] += int(frequency)
			terms[token.Class][field]++
			counts[field]++
		}
		q.overlay.removedDF[token] = counts
	}
	for class, fields := range doc.lengths {
		for field, length := range fields {
			if seen[class][field] < min(length, math.MaxUint16) || terms[class][field] != doc.terms[class][field] {
				return diskInvalid("incomplete forward term references")
			}
		}
	}
	return nil
}

func (q *diskQuery) liveDF(token Token, stored diskTermValue) ([numDocumentFields]int, bool, error) {
	df := stored.df
	removed := q.overlay.removedDF[token]
	live := false
	for field := range df {
		if removed[field] > df[field] {
			return df, false, diskInvalid("expiry document frequency underflows")
		}
		df[field] -= removed[field]
		if added := q.overlay.terms[token]; added != nil {
			if added.df[field] > math.MaxInt-df[field] {
				return df, false, diskInvalid("live document frequency overflows")
			}
			df[field] += added.df[field]
		}
		if uint64(df[field]) > q.stats[token.Class][field].Count {
			return df, false, diskInvalid("live document frequency exceeds corpus")
		}
		live = live || df[field] != 0
	}
	return df, live, nil
}
