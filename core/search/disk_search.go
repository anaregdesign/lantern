package search

import (
	"bytes"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"iter"
	"math"
	"sort"
	"strings"
	"time"

	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

const (
	diskReadBytes   = 128 << 20
	diskCursorBytes = 8 << 20
	diskQueryBytes  = 16 << 10
	diskQueryTerms  = 1024
)

// Search evaluates a query at Source().Watermark with fixed-cut corpus
// statistics. The caller decides whether that base can serve its current graph
// cut. Any cancellation, budget failure, or malformed row discards all results.
func (idx *DiskIndex) Search(ctx context.Context, query string, k int, accept func(string) bool, opts MatchOptions, phrase bool, budget Budget) ([]Result[string], Stats, error) {
	return idx.SearchAt(ctx, query, k, accept, opts, phrase, budget, idx.footer.Source.Watermark)
}

// SearchAt evaluates the immutable base while its liveness statistics remain
// valid. The caller still verifies the graph source cut and authority.
func (idx *DiskIndex) SearchAt(ctx context.Context, query string, k int, accept func(string) bool, opts MatchOptions, phrase bool, budget Budget, now time.Time) ([]Result[string], Stats, error) {
	return idx.SearchAtWithChanges(ctx, query, k, accept, opts, phrase, budget, now, nil)
}

// SearchAtWithChanges uses the caller's complete, verified stream of final
// changed document postimages in strictly ascending Key order. A nil Document
// removes that Key. Source verification and hydration remain caller-owned.
func (idx *DiskIndex) SearchAtWithChanges(ctx context.Context, query string, k int, accept func(string) bool, opts MatchOptions, phrase bool, budget Budget, now time.Time, changes iter.Seq2[DiskDocument, error]) ([]Result[string], Stats, error) {
	return idx.SearchPrefixAtWithChanges(ctx, query, "", k, accept, opts, phrase, budget, now, changes)
}

// SearchPrefixAtWithChanges restricts candidates to a binary key prefix and
// the optional accept predicate. It uses the complete live corpus statistics
// and validates every referenced live document before applying either filter.
func (idx *DiskIndex) SearchPrefixAtWithChanges(ctx context.Context, query, keyPrefix string, k int, accept func(string) bool, opts MatchOptions, phrase bool, budget Budget, now time.Time, changes iter.Seq2[DiskDocument, error]) ([]Result[string], Stats, error) {
	return idx.SearchPrefixAtWithWorkspace(ctx, query, keyPrefix, k, accept, opts, phrase, budget, now, changes, nil)
}

// SearchPrefixAtWithWorkspace lends one temporary workspace for analysis,
// planning, overlays and their input rows, posting cursors, authorized positions
// and retained ranks.
// The callback receives the live total needed at each allocation; the caller
// owns the high-water reservation and releases or settles it after ranking.
func (idx *DiskIndex) SearchPrefixAtWithWorkspace(ctx context.Context, query, keyPrefix string, k int, accept func(string) bool, opts MatchOptions, phrase bool, budget Budget, now time.Time, changes iter.Seq2[DiskDocument, error], reserveWorkspace func(uint64) error) ([]Result[string], Stats, error) {
	if now.Before(idx.footer.Source.Watermark) {
		return nil, Stats{}, ErrIndexIncomplete
	}
	budget = diskBoundBudget(budget)
	work := newWorkTracker(ctx, budget)
	ctx = work.ctx
	if err := work.check(); err != nil {
		return nil, work.stats, err
	}
	if k <= 0 {
		return nil, work.stats, nil
	}
	if err := work.visit(WorkQueryBytes, int64(len(query))); err != nil {
		return nil, work.stats, err
	}
	select {
	case idx.readers <- struct{}{}:
		defer func() { <-idx.readers }()
	case <-ctx.Done():
		return nil, work.stats, ctx.Err()
	}
	q := diskQuery{
		index: idx, work: work, reserveWorkspace: reserveWorkspace,
		now: now, stats: idx.footer.Stats, capacity: idx.footer.Capacity, keyPrefix: keyPrefix,
	}
	started := time.Now()
	tokens, tokenBacking, err := q.analyzeQuery(query)
	if err != nil {
		return nil, work.stats, err
	}
	if err := work.visit(WorkQueryTokens, int64(len(tokens))); err != nil {
		return nil, work.stats, err
	}
	if tokenBacking != 0 {
		tokens = diskWorkspaceQueryTerms(tokens, opts, phrase)
	} else if phrase {
		tokens = diskPhraseTokens(tokens)
	} else {
		tokens = queryTermsForMatchOptions(distinctQueryTerms(tokens), opts)
	}
	if err := work.visit(WorkQueryClauses, int64(len(tokens))); err != nil {
		return nil, work.stats, err
	}
	if err := work.visit(WorkQueryTerms, int64(len(tokens))); err != nil {
		return nil, work.stats, err
	}
	work.stats.AnalysisDuration = time.Since(started)
	if len(tokens) == 0 {
		return nil, work.stats, nil
	}

	snap, err := idx.db.Snapshot()
	if err != nil {
		return nil, work.stats, err
	}
	defer snap.Close()
	q.snap = snap
	if err := q.checkSearchSeal(); err != nil {
		return nil, work.stats, err
	}
	if tokenBacking != 0 {
		// The caller's change stream can admit its checkpoint before it
		// yields any rows. Publish what survived analysis, not its peak.
		if err := q.admitWorkspace(0); err != nil {
			return nil, work.stats, err
		}
	}
	if err := q.applyChanges(changes); err != nil {
		return nil, work.stats, err
	}
	if err := q.applyDueDeadlines(); err != nil {
		return nil, work.stats, err
	}
	if err := q.validateCapacity(); err != nil {
		return nil, work.stats, err
	}
	started = time.Now()
	plan, err := q.plan(tokens, opts, phrase)
	q.planningBytes -= tokenBacking // term cache keys still borrow the analysis text
	work.stats.ExpansionDuration = time.Since(started)
	if err != nil || plan.impossible {
		return nil, work.stats, err
	}
	started = time.Now()
	results, err := q.execute(plan, k, accept)
	work.stats.SelectionDuration = time.Since(started)
	return results, work.stats, err
}

func diskBoundBudget(budget Budget) Budget {
	if budget.MaxQueryBytes <= 0 {
		budget.MaxQueryBytes = diskQueryBytes
	}
	if budget.MaxQueryTerms <= 0 {
		budget.MaxQueryTerms = diskQueryTerms
	}
	if budget.MaxDictionaryVisits <= 0 {
		budget.MaxDictionaryVisits = 1_000_000
	}
	if budget.MaxPostingVisits <= 0 {
		budget.MaxPostingVisits = 10_000_000
	}
	if budget.MaxPositionVisits <= 0 {
		budget.MaxPositionVisits = 10_000_000
	}
	if budget.MaxExpirationVisits <= 0 {
		budget.MaxExpirationVisits = 100_000
	}
	budget.MaxDiskReadBytes = diskLimit(budget.MaxDiskReadBytes, diskReadBytes)
	budget.MaxChangeVisits = diskLimit(budget.MaxChangeVisits, maxDiskChangedDocuments)
	return budget
}

func diskLimit(limit, upper int64) int64 {
	if limit <= 0 {
		return upper
	}
	return min(limit, upper)
}

func diskPhraseTokens(tokens []Token) []Token {
	terms := phraseTermsFromTokens(tokens)
	phrase := make([]Token, 0, len(terms))
	for _, term := range terms {
		phrase = append(phrase, Token{Class: ClassWord, Term: term})
	}
	return phrase
}

type diskQuery struct {
	index            *DiskIndex
	snap             *tarp.Snapshot
	work             *workTracker
	terms            map[Token]*diskQueryTerm
	cursorBytes      int
	cursorKeyBytes   uint64
	rankBackingBytes uint64
	rankKeyBytes     uint64
	rankInputBytes   uint64
	planningBytes    uint64
	preparedBytes    uint64
	overlayReadBytes uint64 // active input frames across nested absolute quotes
	now              time.Time
	stats            [numTokenClasses][numDocumentFields]diskFieldStats
	capacity         diskCapacity
	overlay          diskQueryOverlay
	keepVersions     bool
	keyPrefix        string
	docLookupKey     []byte
	reserveWorkspace func(uint64) error
	capacityOnly     bool // Admission and inspection charge every posting but need only its document frequencies.
}

// The overlay uses its existing byte census, with room for Go map and slice
// backing growth. Cursor blocks own their encoded values until the last
// inline position reference is retired.
func (q *diskQuery) admitWorkspace(extra uint64) error {
	if q.reserveWorkspace == nil {
		return nil
	}
	overlay := uint64(q.overlay.bytes-q.overlay.positionBytes) * 4
	if !q.capacityOnly {
		overlay += uint64(q.overlay.positionBytes)
	}
	if overlay != 0 {
		overlay += 2048 // initial backing for the overlay maps
	}
	if len(q.overlay.addedKeys) != 0 {
		overlay += 512 + 64*uint64(len(q.overlay.addedKeys))
	}
	owned := overlay + q.cursorKeyBytes + uint64(q.cursorBytes) + q.rankBackingBytes + q.rankKeyBytes + q.rankInputBytes
	owned += q.planningBytes + q.preparedBytes + q.overlayReadBytes
	if extra > math.MaxUint64-owned {
		return &BudgetExceededError{Kind: WorkDiskReadBytes, Limit: q.work.budget.MaxDiskReadBytes}
	}
	return q.reserveWorkspace(owned + extra)
}

func (q *diskQuery) read(key []byte) ([]byte, error) {
	if err := q.work.visit(WorkDiskReadBytes, int64(len(key))); err != nil {
		return nil, err
	}
	value, err := tarpstorage.SearchRecords.Read(q.work.ctx, q.snap, key, nil)
	if err != nil {
		return nil, err
	}
	if err := q.work.visit(WorkDiskReadBytes, int64(len(value))); err != nil {
		return nil, err
	}
	return value, nil
}

// keyBacking is the key storage not already covered by the caller's census.
func (q *diskQuery) readAdmittedValue(key []byte, keyBacking uint64, admit func(uint64) error) ([]byte, error) {
	if q.reserveWorkspace == nil {
		return q.read(key)
	}
	if err := q.work.visit(WorkDiskReadBytes, int64(len(key))); err != nil {
		return nil, err
	}
	lookup := uint64(len(key))
	if err := admit(keyBacking + lookup); err != nil {
		return nil, err
	}
	value, err := tarpstorage.SearchRecords.Read(q.work.ctx, q.snap, key, func(width int64) error {
		return admit(keyBacking + 2*lookup + 2*uint64(width))
	})
	if err != nil {
		return nil, err
	}
	if err := q.work.visit(WorkDiskReadBytes, int64(len(value))); err != nil {
		return nil, err
	}
	return value, nil
}

func (q *diskQuery) required(key []byte) ([]byte, error) {
	value, err := q.read(key)
	if errors.Is(err, tarp.ErrNotFound) {
		return nil, diskInvalid("missing published index row")
	}
	return value, err
}

func (q *diskQuery) checkSearchSeal() error {
	key := diskKey(q.index.base, diskFooterRow)
	if err := q.work.visit(WorkDiskReadBytes, int64(len(key))); err != nil {
		return err
	}
	value, err := readDiskFooter(q.work.ctx, q.snap, key)
	if errors.Is(err, tarp.ErrNotFound) {
		return diskInvalid("missing published index row")
	}
	if err != nil {
		return err
	}
	if err := q.work.visit(WorkDiskReadBytes, int64(len(value))); err != nil {
		return err
	}
	if !bytes.Equal(value, q.index.seal) {
		return diskInvalid("commit footer changed")
	}
	return nil
}

type diskQueryTerm struct {
	token   Token
	meta    diskTermValue
	liveDF  [numDocumentFields]int
	posting diskPosting
	planned bool
}

type diskPostingCursor struct {
	term     *diskQueryTerm
	prefix   []byte
	lower    []byte
	upper    []byte
	block    diskDecoder
	bytes    int
	count    uint64
	blockID  uint64
	previous uint64
	blocks   uint64
	seen     uint64
	fieldDF  [numDocumentFields]int
	baseDone bool
	added    []diskPosting
}

func (c *diskPostingCursor) advance(q *diskQuery) (bool, error) {
	if c.baseDone {
		return c.advanceOverlay(q)
	}
	if c.count == 0 {
		if !c.block.success() {
			return false, diskInvalid("trailing posting block bytes")
		}
		q.cursorBytes -= c.bytes
		c.bytes, c.block = 0, diskDecoder{}
		c.term.posting = diskPosting{}
		row, err, ok := c.nextBlock(q)
		if err != nil {
			return false, err
		}
		if !ok {
			c.baseDone = true
			if c.blocks != c.term.meta.blocks || c.seen != c.term.meta.documents || c.fieldDF != c.term.meta.df {
				return false, diskInvalid("incomplete posting stream")
			}
			return c.advanceOverlay(q)
		}
		if err := c.openBlock(q, row); err != nil {
			return false, err
		}
	}
	if err := q.work.visit(WorkPostingVisits, 1); err != nil {
		return false, err
	}
	gap := c.block.number()
	posting := decodeDiskPosting(&c.block)
	if c.block.bad || gap == 0 || gap > math.MaxUint64-c.previous {
		return false, diskInvalid("malformed posting")
	}
	posting.id = c.previous + gap
	if c.previous == 0 && posting.id != c.blockID || posting.id > q.index.footer.Documents || c.seen == c.term.meta.documents {
		return false, diskInvalid("posting ID out of bounds")
	}
	for field, frequency := range posting.frequency {
		if frequency != 0 {
			c.fieldDF[field]++
		}
	}
	c.count--
	c.seen++
	c.previous = posting.id
	c.term.posting = posting
	return true, nil
}

func (c *diskPostingCursor) advanceOverlay(q *diskQuery) (bool, error) {
	if len(c.added) == 0 {
		c.term.posting = diskPosting{}
		return false, nil
	}
	if err := q.work.visit(WorkPostingVisits, 1); err != nil {
		return false, err
	}
	c.term.posting = c.added[0]
	c.added = c.added[1:]
	return true, nil
}

func (c *diskPostingCursor) nextBlock(q *diskQuery) (tarp.Entry, error, bool) {
	if q.reserveWorkspace != nil {
		return c.nextAdmittedBlock(q)
	}
	for row, err := range tarpstorage.SearchRecords.Scan(q.work.ctx, q.snap, c.lower, c.upper) {
		if err != nil {
			return tarp.Entry{}, err, false
		}
		_, c.lower = tarp.PrefixRange(row.Key)
		return row, nil, true
	}
	return tarp.Entry{}, q.work.check(), false
}

func (c *diskPostingCursor) nextAdmittedBlock(q *diskQuery) (tarp.Entry, error, bool) {
	keys := tarpstorage.SearchRecords.Keys(q.work.ctx, q.snap, c.lower, c.upper, func(width int) error {
		// The admitted cursor already owns the prefix, next encoded key
		// and range bounds. An ordered DocID adds exactly eight bytes.
		if width != len(c.prefix)+8 {
			return diskInvalid("invalid posting block key length")
		}
		return nil
	})
	for key, err := range keys {
		if err != nil {
			return tarp.Entry{}, err, false
		}
		value, err := tarpstorage.SearchRecords.Read(q.work.ctx, q.snap, key, func(width int64) error {
			if err := q.checkBlockSize(len(key), width); err != nil {
				return err
			}
			// Retain the encoded block, with room for the overlapping read
			// and the cursor's independently owned value.
			return q.admitWorkspace(2 * uint64(width))
		})
		if errors.Is(err, tarp.ErrNotFound) {
			return tarp.Entry{}, diskInvalid("missing published posting block"), false
		}
		if err != nil {
			return tarp.Entry{}, err, false
		}
		_, c.lower = tarp.PrefixRange(key)
		return tarp.Entry{Key: key, Value: value}, nil, true
	}
	return tarp.Entry{}, q.work.check(), false
}

func (q *diskQuery) checkBlockSize(keyBytes int, valueBytes int64) error {
	if err := q.work.visit(WorkDiskReadBytes, int64(keyBytes)+valueBytes); err != nil {
		return err
	}
	if valueBytes > diskPostingBlockSize {
		return diskInvalid("posting block exceeds size limit")
	}
	if valueBytes > int64(diskCursorBytes-q.cursorBytes) {
		return &BudgetExceededError{Kind: WorkDiskReadBytes, Limit: diskCursorBytes}
	}
	return nil
}

func (c *diskPostingCursor) openBlock(q *diskQuery, row tarp.Entry) error {
	if q.reserveWorkspace == nil {
		if err := q.checkBlockSize(len(row.Key), int64(len(row.Value))); err != nil {
			return err
		}
	}
	id, err := diskNumberKey(row.Key, c.prefix)
	if err != nil {
		return err
	}
	c.block = diskDecoder{data: row.Value}
	count := c.block.number()
	if c.block.bad || count == 0 || count > diskPostingBlockDocs || id <= c.previous || c.blocks == c.term.meta.blocks {
		return diskInvalid("invalid posting block bounds")
	}
	c.blockID, c.previous, c.count, c.bytes = id, 0, count, len(row.Value)
	c.blocks++
	q.cursorBytes += c.bytes
	return nil
}

type diskCursorHeap []*diskPostingCursor

func (h diskCursorHeap) Len() int           { return len(h) }
func (h diskCursorHeap) Less(i, j int) bool { return h[i].term.posting.id < h[j].term.posting.id }
func (h diskCursorHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *diskCursorHeap) Push(x any)        { *h = append(*h, x.(*diskPostingCursor)) }
func (h *diskCursorHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return x
}

func diskPostingCursorWork(term Token) uint64 {
	// Cursor and heap slot, plus mutually live escaped key/prefix bounds.
	return 512 + 16*uint64(len(term.Term))
}

func (q *diskQuery) execute(plan diskPlan, k int, accept func(string) bool) ([]Result[string], error) {
	var cursors diskCursorHeap
	for _, term := range q.terms {
		if term == nil {
			continue
		}
		if q.reserveWorkspace != nil {
			q.cursorKeyBytes += diskPostingCursorWork(term.token)
			if err := q.admitWorkspace(0); err != nil {
				return nil, err
			}
		}
		prefix := diskKey(q.index.base, diskPostingRow, uint8(term.token.Class), term.token.Term)
		lower, upper := tarp.PrefixRange(prefix)
		cursor := &diskPostingCursor{term: term, prefix: prefix, lower: lower, upper: upper}
		if added := q.overlay.terms[term.token]; added != nil {
			cursor.added = added.postings
		}
		more, err := cursor.advance(q)
		if err != nil {
			return nil, err
		}
		if more {
			cursors = append(cursors, cursor)
		} else if q.reserveWorkspace != nil {
			q.cursorKeyBytes -= diskPostingCursorWork(cursor.term.token)
		}
	}
	heap.Init(&cursors)
	if len(cursors) == 0 {
		return nil, nil
	}
	capacity := min(k, 1024)
	if q.reserveWorkspace != nil {
		q.rankBackingBytes = 24 * uint64(capacity) // string header and score
		if err := q.admitWorkspace(0); err != nil {
			return nil, err
		}
	}
	results := topKHeap[string]{entries: make([]Result[string], 0, capacity), better: resultOrder[string](strings.Compare).betterResult}
	for len(cursors) != 0 {
		id := cursors[0].term.posting.id
		if err := q.selectCandidate(plan, &results, k, id, accept); err != nil {
			return nil, err
		}
		for len(cursors) != 0 && cursors[0].term.posting.id == id {
			cursor := heap.Pop(&cursors).(*diskPostingCursor)
			more, err := cursor.advance(q)
			if err != nil {
				return nil, err
			}
			if more {
				heap.Push(&cursors, cursor)
			} else if q.reserveWorkspace != nil {
				q.cursorKeyBytes -= diskPostingCursorWork(cursor.term.token)
			}
		}
	}
	if len(results.entries) == 0 {
		return nil, nil
	}
	sort.Slice(results.entries, func(i, j int) bool { return results.better(results.entries[i], results.entries[j]) })
	return results.entries, nil
}

func (q *diskQuery) selectCandidate(plan diskPlan, results *topKHeap[string], k int, id uint64, accept func(string) bool) error {
	if err := q.work.candidateVisit(); err != nil {
		return err
	}
	if _, excluded := q.overlay.excluded[id]; excluded {
		return q.work.candidateSkip()
	}
	doc, err := q.document(id, q.keyPrefix)
	if err != nil {
		return err
	}
	if !expirationLiveAt(doc.expiration, q.now) {
		return diskInvalid("expired document in live posting")
	}
	if doc.key == "" {
		return q.work.candidateSkip()
	}
	if q.reserveWorkspace != nil && id <= q.index.footer.Documents {
		// The row read covered the detached key. Keep it charged during
		// scoring until the rank window adopts it or this candidate ends.
		q.rankInputBytes = uint64(len(doc.key))
		defer func() { q.rankInputBytes = 0 }()
	}
	contains := candidateFilterFromContext[string](q.work.ctx)
	if (contains != nil && !contains(doc.key)) || (accept != nil && !accept(doc.key)) {
		return q.work.candidateSkip()
	}
	score, matched, err := q.score(plan, doc, id)
	if err != nil {
		return err
	}
	if !matched {
		return q.work.candidateSkip()
	}
	result := Result[string]{ID: doc.key, Score: score}
	replacing := len(results.entries) == k
	if replacing && !results.better(result, results.entries[0]) {
		return nil
	}
	if q.reserveWorkspace != nil {
		if err := q.admitRank(results, k, replacing); err != nil {
			return err
		}
	}
	if replacing {
		results.entries[0] = result
		heap.Fix(results, 0)
	} else {
		heap.Push(results, result)
	}
	return nil
}

func (q *diskQuery) admitRank(results *topKHeap[string], limit int, replacing bool) error {
	if !replacing && len(results.entries) == cap(results.entries) {
		capacity := len(results.entries) + 1
		if len(results.entries) <= math.MaxInt/2 {
			capacity = min(limit, max(capacity, 2*len(results.entries)))
		}
		newBacking := 24 * uint64(capacity)
		if err := q.admitWorkspace(newBacking); err != nil {
			return err
		}
		entries := make([]Result[string], len(results.entries), capacity)
		copy(entries, results.entries)
		results.entries = entries
		q.rankBackingBytes = newBacking
	} else if err := q.admitWorkspace(0); err != nil {
		return err
	}
	if replacing {
		old := results.entries[0].ID
		if _, borrowed := q.overlay.addedKeys[old]; !borrowed {
			q.rankKeyBytes -= uint64(len(old))
		}
	}
	q.rankKeyBytes += q.rankInputBytes
	q.rankInputBytes = 0
	return nil
}

func (q *diskQuery) document(id uint64, keyPrefix string) (diskDocValue, error) {
	if id > q.index.footer.Documents {
		doc, ok := q.overlay.addedDocs[id]
		if !ok {
			return diskDocValue{}, diskInvalid("missing changed document")
		}
		if !strings.HasPrefix(doc.key, keyPrefix) {
			doc.key = ""
		}
		return doc, nil
	}
	key := q.documentLookupKey(id)
	// The read quote covers the owned row and the copy of its matching key.
	value, err := q.readAdmittedValue(key, diskSliceBytes(key), q.admitWorkspace)
	if errors.Is(err, tarp.ErrNotFound) {
		return diskDocValue{}, diskInvalid("missing published index row")
	}
	if err != nil {
		return diskDocValue{}, err
	}
	doc, err := decodeDiskDocWithinPrefix(value, keyPrefix)
	doc.version = nil // Ranking keeps no borrowed view of the encoded row.
	return doc, err
}

func (q *diskQuery) documentLookupKey(id uint64) []byte {
	if q.docLookupKey == nil {
		q.docLookupKey = diskKey(q.index.base, diskDocIDRow, id)
	} else {
		// Ordered keys end in the fixed-width, big-endian uint64 DocID.
		binary.BigEndian.PutUint64(q.docLookupKey[len(q.docLookupKey)-8:], id)
	}
	return q.docLookupKey
}

func (q *diskQuery) score(plan diskPlan, doc diskDocValue, id uint64) (float64, bool, error) {
	var score float64
	var coverage int
	var matched bool
	for _, clause := range plan.clauses {
		clauseMatched := false
		for _, term := range clause.terms {
			if err := q.work.visit(WorkPostingVisits, 1); err != nil {
				return 0, false, err
			}
			if term.posting.id != id {
				continue
			}
			clauseMatched, matched = true, true
			contribution, err := q.scoreTerm(term, doc)
			if err != nil {
				return 0, false, err
			}
			score += contribution
			if math.IsNaN(score) || math.IsInf(score, 0) {
				return 0, false, nil
			}
		}
		if clause.class == ClassWord && clauseMatched {
			coverage++
		}
	}
	if !matched || coverage < plan.threshold {
		return 0, false, nil
	}
	if plan.phrase {
		match, err := q.phraseMatches(plan.exact, id)
		return score, match, err
	}
	if q.index.config.positions && q.index.config.proximityWeight != 0 && len(plan.exact) >= 2 {
		bonus, err := q.proximity(plan.exact, id)
		if err != nil {
			return 0, false, err
		}
		score += q.index.config.proximityWeight * bonus
	}
	return score, !math.IsNaN(score) && !math.IsInf(score, 0), nil
}

func (q *diskQuery) scoreTerm(term *diskQueryTerm, doc diskDocValue) (float64, error) {
	class := term.token.Class
	var score float64
	for field, frequency := range term.posting.frequency {
		if frequency == 0 {
			continue
		}
		stats := q.stats[class][field]
		length := doc.lengths[class][field]
		if term.liveDF[field] == 0 || stats.Count == 0 || length < int(frequency) || uint64(length) > stats.Length {
			return 0, diskInvalid("posting contradicts corpus statistics")
		}
		score += q.index.config.scorer.Score(TermStats{
			TF: int(frequency), DF: term.liveDF[field], N: int(stats.Count),
			DocLen: length, AvgLen: float64(stats.Length) / float64(stats.Count),
			Class: class, Field: FieldID(field),
		})
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return math.NaN(), nil
		}
	}
	return score, nil
}

func (q *diskQuery) phraseMatches(terms []*diskQueryTerm, id uint64) (bool, error) {
	for field := range numDocumentFields {
		allPresent := true
		for _, term := range terms {
			if term.posting.id != id || term.posting.frequency[field] == 0 {
				allPresent = false
				break
			}
		}
		if !allPresent {
			continue
		}
		positions, _, err := q.positionsFor(terms, id, int(field), 0)
		if err != nil {
			return false, err
		}
		if len(positions) == len(terms) && phraseAdjacentDecoded(positions) {
			return true, nil
		}
	}
	return false, nil
}

func (q *diskQuery) proximity(terms []*diskQueryTerm, id uint64) (float64, error) {
	var best float64
	var scratch executorScratch
	for field := range numDocumentFields {
		positions, held, err := q.positionsFor(terms, id, int(field), scratch.proximityBytes())
		if err != nil {
			return 0, err
		}
		var reserve func(uint64) error
		if q.reserveWorkspace != nil {
			reserve = func(bytes uint64) error {
				return q.admitWorkspace(held + min(bytes, math.MaxUint64-held))
			}
		}
		bonus, err := scratch.proximityBonusWithWorkspace(positions, q.work, reserve)
		if err != nil {
			return 0, err
		}
		best = max(best, bonus)
	}
	return best, nil
}

func (q *diskQuery) positionsFor(terms []*diskQueryTerm, id uint64, field int, scratchBytes uint64) ([][]uint64, uint64, error) {
	var out [][]uint64
	var cache map[*diskQueryTerm][]uint64
	var held, retained uint64
	for _, term := range terms {
		if term.posting.id != id || term.posting.positions[field] == 0 {
			continue
		}
		count := term.posting.positions[field]
		if count > uint64(q.work.budget.MaxPositionVisits) {
			return nil, 0, &BudgetExceededError{Kind: WorkPositionVisits, Limit: q.work.budget.MaxPositionVisits}
		}
		if err := q.work.visit(WorkPositionVisits, int64(count)); err != nil {
			return nil, 0, err
		}
		if out == nil {
			if q.reserveWorkspace != nil {
				// The result slice and term map coexist for the field.
				held = 24 * uint64(len(terms))
				retained = scratchBytes + 128*uint64(len(terms))
				if err := q.admitWorkspace(retained); err != nil {
					return nil, 0, err
				}
			}
			out = make([][]uint64, 0, len(terms))
			cache = make(map[*diskQueryTerm][]uint64, len(terms))
		}
		positions := cache[term]
		if term.posting.overlay != nil {
			positions = term.posting.overlay[field]
		}
		if positions == nil {
			if q.reserveWorkspace != nil {
				// Backing growth and its previous array can coexist. Each
				// checked chunk has at most ten bytes per position, with an
				// escaped term key and one independently owned Tarp value.
				var scratch uint64
				if len(term.posting.inline[field]) == 0 {
					scratch = 512 + 16*uint64(len(term.token.Term)) + 40*min(count, diskPositionChunk)
				}
				// Four uint64 widths cover capacity rounding and
				// simultaneous old/new Go backing arrays during growth.
				if scratch > math.MaxUint64-retained || count > (math.MaxUint64-retained-scratch)/32 {
					return nil, 0, &BudgetExceededError{Kind: WorkPositionVisits, Limit: q.work.budget.MaxPositionVisits}
				}
				retained += 32 * count
				if err := q.admitWorkspace(retained + scratch); err != nil {
					return nil, 0, err
				}
			}
			var err error
			positions, err = q.readPositions(term.token, id, field, count, term.posting.inline[field])
			if err != nil {
				return nil, 0, err
			}
			if q.reserveWorkspace != nil {
				// Only this term's decoded backing is newly owned. The
				// map and decoder temporaries end with the field read.
				held += 8 * uint64(cap(positions))
			}
			cache[term] = positions
		}
		out = append(out, positions)
	}
	return out, held, nil
}

func (q *diskQuery) readPositions(token Token, id uint64, field int, count uint64, inline []byte) ([]uint64, error) {
	positions := make([]uint64, 0, min(count, diskPositionChunk))
	if len(inline) != 0 {
		return decodeDiskPositions(positions, inline, count)
	}
	for chunk := uint64(0); count != 0; chunk++ {
		key := diskKey(q.index.base, diskPositionRow, uint8(token.Class), token.Term, id, uint8(field), chunk)
		n := min(count, diskPositionChunk)
		value, err := q.readPositionChunk(key, n)
		if err != nil {
			return nil, err
		}
		positions, err = decodeDiskPositions(positions, value, n)
		if err != nil {
			return nil, err
		}
		count -= n
	}
	return positions, nil
}

func (q *diskQuery) readPositionChunk(key []byte, count uint64) ([]byte, error) {
	if q.reserveWorkspace == nil {
		return q.required(key)
	}
	if err := q.work.visit(WorkDiskReadBytes, int64(len(key))); err != nil {
		return nil, err
	}
	value, err := tarpstorage.SearchRecords.Read(q.work.ctx, q.snap, key, func(width int64) error {
		if err := q.work.visit(WorkDiskReadBytes, width); err != nil {
			return err
		}
		if width < int64(count) || width > 10*int64(count) {
			return diskInvalid("invalid position chunk length")
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return nil, diskInvalid("missing published index row")
	}
	return value, err
}

func decodeDiskPositions(positions []uint64, value []byte, count uint64) ([]uint64, error) {
	if count > diskPositionChunk || uint64(len(value)) < count || uint64(len(value)) > count*10 {
		return nil, diskInvalid("invalid position chunk length")
	}
	d := diskDecoder{data: value}
	var position uint64
	for range count {
		gap := d.number()
		if gap > math.MaxUint64-position {
			return nil, diskInvalid("position gap overflows")
		}
		position += gap
		if len(positions) != 0 && position <= positions[len(positions)-1] {
			return nil, diskInvalid("unordered positions")
		}
		positions = append(positions, position)
	}
	if !d.success() {
		return nil, diskInvalid("malformed position chunk")
	}
	return positions, nil
}
