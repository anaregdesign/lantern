package search

import (
	"bytes"
	"cmp"
	"container/heap"
	"errors"
	"iter"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/anaregdesign/lantern/core/search/internal/analysis"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

type diskClause struct {
	class TokenClass
	terms []*diskQueryTerm
}

type diskPlan struct {
	clauses    []diskClause
	exact      []*diskQueryTerm // ordered, including repeated terms, for phrase/boost
	threshold  int
	phrase     bool
	impossible bool
}

func (q *diskQuery) analyzeQuery(query string) ([]Token, uint64, error) {
	analyzer, ok := q.index.config.analyzer.(analysis.WorkspaceQueryAnalyzer)
	if q.reserveWorkspace == nil || !ok {
		return q.index.config.analyzeQuery(query), 0, nil
	}
	tokens, textBytes, err := analyzer.AnalyzeQueryWithWorkspace(query, q.admitWorkspace)
	backing := diskSliceBytes(tokens)
	q.planningBytes = backing + textBytes
	return tokens, backing, err
}

// Only the built-in metered analysis lends exclusively owned token backing.
func diskWorkspaceQueryTerms(tokens []Token, opts MatchOptions, phrase bool) []Token {
	if !phrase {
		slices.SortFunc(tokens, func(a, b Token) int {
			if order := cmp.Compare(a.Class, b.Class); order != 0 {
				return order
			}
			return strings.Compare(a.Term, b.Term)
		})
		tokens = slices.Compact(tokens)
		if !opts.expandsTerms() {
			return tokens
		}
	}
	wordCount := 0
	for wordCount < len(tokens) && tokens[wordCount].Class == ClassWord {
		wordCount++
	}
	out := tokens[:wordCount]
	for _, token := range tokens[wordCount:] {
		if phrase && token.Class != ClassWord {
			continue
		}
		if !phrase && token.Class == ClassGram {
			if _, duplicate := slices.BinarySearchFunc(tokens[:wordCount], token.Term, func(word Token, term string) int {
				return strings.Compare(word.Term, term)
			}); duplicate {
				continue
			}
		}
		out = append(out, token)
	}
	clear(tokens[len(out):])
	return out
}

func diskSliceBytes[T any](items []T) uint64 {
	var zero T
	return uint64(cap(items)) * uint64(unsafe.Sizeof(zero))
}

func (q *diskQuery) retainPlanning(bytes uint64) error {
	if q.reserveWorkspace != nil {
		if err := q.admitWorkspace(bytes); err != nil {
			return err
		}
		q.planningBytes += bytes
	}
	return nil
}

func appendDiskPlan[S ~[]T, T any](q *diskQuery, items S, item T) (S, error) {
	if q.reserveWorkspace != nil && len(items) == cap(items) {
		capacity := max(1, 2*cap(items))
		var zero T
		if err := q.retainPlanning(uint64(capacity) * uint64(unsafe.Sizeof(zero))); err != nil {
			return nil, err
		}
		grown := make(S, len(items), capacity)
		copy(grown, items)
		q.planningBytes -= diskSliceBytes(items)
		items = grown
	}
	return append(items, item), nil
}

func (q *diskQuery) term(token Token) (*diskQueryTerm, error) {
	if term, known := q.terms[token]; known {
		return term, nil
	}
	value, err := q.readTerm(token)
	var meta diskTermValue
	if !errors.Is(err, tarp.ErrNotFound) {
		if err != nil {
			return nil, err
		}
		meta, err = decodeDiskTerm(value)
		if err != nil {
			return nil, err
		}
	}
	if meta.documents > q.index.footer.Documents {
		return nil, diskInvalid("term references too many documents")
	}
	for field, df := range meta.df {
		if uint64(df) > q.index.footer.Stats[token.Class][field].Count {
			return nil, diskInvalid("document frequency exceeds corpus count")
		}
	}
	df, live, err := q.liveDF(token, meta)
	if err != nil {
		return nil, err
	}
	// Sparse Go map groups and overlapping grow backing, even for misses.
	needed := 4 * (uint64(unsafe.Sizeof(Token{})) + uint64(unsafe.Sizeof((*diskQueryTerm)(nil))) + 1)
	if q.terms == nil {
		needed += 512
	}
	if live {
		needed += uint64(unsafe.Sizeof(diskQueryTerm{}))
	}
	if err := q.retainPlanning(needed); err != nil {
		return nil, err
	}
	if q.terms == nil {
		q.terms = make(map[Token]*diskQueryTerm)
	}
	var term *diskQueryTerm
	if live {
		term = &diskQueryTerm{token: token, meta: meta, liveDF: df}
	}
	q.terms[token] = term
	return term, nil
}

// The ordered tuple builds a short fixed prefix and, if needed, an escaped string.
func diskTupleKeyWork(text string) uint64 {
	return diskEscapedKeyWork(len(text) + strings.Count(text, "\x00"))
}

func diskEscapedKeyWork(width int) uint64 { return 512 + 4*uint64(width) }

func (q *diskQuery) readTerm(token Token) ([]byte, error) {
	if q.reserveWorkspace == nil {
		return q.read(diskKey(q.index.base, diskTermRow, uint8(token.Class), token.Term))
	}
	if err := q.admitWorkspace(diskTupleKeyWork(token.Term)); err != nil {
		return nil, err
	}
	key := diskKey(q.index.base, diskTermRow, uint8(token.Class), token.Term)
	if err := q.work.visit(WorkDiskReadBytes, int64(len(key))); err != nil {
		return nil, err
	}
	value, err := q.readAdmittedTermValue(key, false)
	if err != nil {
		return nil, err
	}
	if err := q.work.visit(WorkDiskReadBytes, int64(len(value))); err != nil {
		return nil, err
	}
	return value, nil
}

func (q *diskQuery) readAdmittedTermValue(key []byte, verifyData bool) ([]byte, error) {
	admit := func(width int64) error {
		// The point lookup holds its string key while materializing the value.
		return q.admitWorkspace(uint64(cap(key)) + uint64(len(key)) + 2*uint64(width))
	}
	if verifyData {
		return tarpstorage.SearchRecords.Verify(q.work.ctx, q.snap, key, admit)
	}
	return tarpstorage.SearchRecords.Read(q.work.ctx, q.snap, key, admit)
}

func (q *diskQuery) plan(tokens []Token, opts MatchOptions, phrase bool) (diskPlan, error) {
	plan := diskPlan{phrase: phrase}
	var words int
	for _, token := range tokens {
		if int(token.Class) >= numTokenClasses {
			continue
		}
		term, err := q.term(token)
		if err != nil {
			return diskPlan{}, err
		}
		if phrase && (term == nil || !q.index.config.positions) {
			return diskPlan{impossible: true}, nil
		}
		if term != nil && token.Class == ClassWord {
			plan.exact, err = appendDiskPlan(q, plan.exact, term)
			if err != nil {
				return diskPlan{}, err
			}
		}
		if phrase {
			if term.planned {
				continue
			}
			term.planned = true
		}
		clause := diskClause{class: token.Class}
		if term != nil {
			clause.terms, err = appendDiskPlan(q, clause.terms, term)
			if err != nil {
				return diskPlan{}, err
			}
		}
		if !phrase && token.Class == ClassWord && opts.expandsTerms() && isExpandable(token.Term) {
			clause.terms, err = q.expand(token, opts, clause.terms)
			if err != nil {
				return diskPlan{}, err
			}
		}
		if token.Class == ClassWord {
			words++
		}
		plan.clauses, err = appendDiskPlan(q, plan.clauses, clause)
		if err != nil {
			return diskPlan{}, err
		}
	}
	if phrase {
		plan.threshold = words
	} else {
		plan.threshold = coverageThreshold(opts, words)
	}
	return plan, nil
}

func (q *diskQuery) expand(token Token, opts MatchOptions, terms []*diskQueryTerm) ([]*diskQueryTerm, error) {
	best, err := q.collectExpansions(token, opts, MaxTermExpansions-len(terms))
	if err != nil {
		return nil, err
	}
	sort.Slice(best, func(i, j int) bool { return betterExpansion(best[i], best[j]) })
	if err := q.work.visit(WorkExpansionRetained, int64(len(best))); err != nil {
		return nil, err
	}
	for i, candidate := range best {
		expanded := Token{Class: token.Class, Term: candidate.term}
		_, known := q.terms[expanded]
		term, err := q.term(expanded)
		if err != nil {
			return nil, err
		}
		if term == nil {
			return nil, diskInvalid("dictionary entry disappeared in snapshot")
		}
		// Transfer an owned string to a new cache key, or drop the copy
		// when the cache already has its own key.
		best[i] = expansionCandidate{}
		if known && candidate.owned {
			q.planningBytes -= uint64(len(candidate.term))
		}
		terms, err = appendDiskPlan(q, terms, term)
		if err != nil {
			return nil, err
		}
	}
	if q.reserveWorkspace != nil {
		q.planningBytes -= diskSliceBytes(best)
	}
	return terms, nil
}

func (q *diskQuery) collectExpansions(token Token, opts MatchOptions, limit int) (expansionTopHeap, error) {
	var best expansionTopHeap
	var fuzzy diskFuzzyScratch
	var seen map[*diskOverlayTerm]struct{}
	var seenBytes uint64
	defer func() { q.planningBytes -= seenBytes + fuzzy.bytes }()
	queryRunes := utf8.RuneCountInString(token.Term)
	consider := func(candidate string, owned bool) (bool, error) {
		if candidate == token.Term {
			return false, nil
		}
		result := expansionCandidate{term: candidate, owned: owned}
		if opts.PrefixTerms && strings.HasPrefix(candidate, token.Term) {
			result.kind = expansionPrefix
			result.quality = utf8.RuneCountInString(candidate) - queryRunes
		} else {
			fuzziness := min(opts.Fuzziness, 2)
			if fuzziness <= 0 {
				return false, nil
			}
			length := utf8.RuneCountInString(candidate)
			if length < queryRunes-fuzziness || length > queryRunes+fuzziness {
				return false, nil
			}
			distance, matched, err := fuzzy.distance(q, token.Term, candidate, queryRunes, fuzziness)
			if err != nil || !matched {
				return false, err
			}
			result.kind, result.quality = expansionFuzzy, distance
		}
		return q.retainExpansion(&best, result, limit)
	}
	err := q.visitExpansionDictionary(token, opts.Fuzziness <= 0, func(candidate string, value []byte) (bool, error) {
		expanded := Token{Class: token.Class, Term: candidate}
		live := true
		if _, expired := q.overlay.removedDF[expanded]; expired {
			meta, err := decodeDiskTerm(value)
			if err != nil {
				return false, err
			}
			_, live, err = q.liveDF(expanded, meta)
			if err != nil {
				return false, err
			}
		}
		if entry := q.overlay.terms[expanded]; entry != nil {
			if q.reserveWorkspace != nil {
				needed := 4 * (uint64(unsafe.Sizeof(entry)) + 1)
				if seen == nil {
					needed += 128
				}
				if err := q.retainPlanning(needed); err != nil {
					return false, err
				}
				seenBytes += needed
			}
			if seen == nil {
				seen = make(map[*diskOverlayTerm]struct{})
			}
			seen[entry] = struct{}{}
		}
		if !live {
			return false, nil
		}
		return consider(candidate, q.reserveWorkspace != nil)
	})
	if err != nil {
		return nil, err
	}
	for expanded, entry := range q.overlay.terms {
		if expanded.Class != token.Class {
			continue
		}
		if _, already := seen[entry]; already {
			continue
		}
		if err := q.work.visit(WorkDictionaryVisits, 1); err != nil {
			return nil, err
		}
		if _, err := consider(expanded.Term, false); err != nil {
			return nil, err
		}
	}
	return best, nil
}

func (q *diskQuery) retainExpansion(best *expansionTopHeap, candidate expansionCandidate, limit int) (bool, error) {
	if q.reserveWorkspace == nil {
		retainExpansion(best, candidate, limit)
		return false, nil
	}
	if len(*best) < limit {
		grown, err := appendDiskPlan(q, *best, candidate)
		if err != nil {
			return false, err
		}
		*best = grown
		if len(*best) == limit {
			heap.Init(best)
		}
		return true, nil
	}
	if !betterExpansion(candidate, (*best)[0]) {
		return false, nil
	}
	if old := (*best)[0]; old.owned {
		q.planningBytes -= uint64(len(old.term))
	}
	(*best)[0] = candidate
	heap.Fix(best, 0)
	return true, nil
}

func (q *diskQuery) visitExpansionDictionary(token Token, prefixOnly bool, visit func(string, []byte) (bool, error)) error {
	var escaped int
	if prefixOnly {
		escaped = len(token.Term) + strings.Count(token.Term, "\x00")
	}
	if err := q.admitWorkspace(512 + 5*uint64(escaped)); err != nil {
		return err
	}
	prefix := diskKey(q.index.base, diskTermRow, uint8(token.Class))
	rangePrefix := prefix
	if prefixOnly {
		rangePrefix = make([]byte, len(prefix), len(prefix)+escaped)
		copy(rangePrefix, prefix)
		rangePrefix = append(rangePrefix, tarp.EncodeOrderedStringPrefix(token.Term)...)
	}
	if q.reserveWorkspace != nil {
		// The range and its iterator each own lower and upper bounds.
		held := uint64(cap(prefix)) + 4*uint64(len(rangePrefix))
		if prefixOnly {
			held += uint64(cap(rangePrefix))
		}
		q.planningBytes += held
		defer func() { q.planningBytes -= held }()
	}
	for row, err := range q.expansionRows(rangePrefix) {
		if err != nil {
			return err
		}
		if err := q.work.visit(WorkDiskReadBytes, int64(len(row.Key)+len(row.Value))); err != nil {
			return err
		}
		if err := q.work.visit(WorkDictionaryVisits, 1); err != nil {
			return err
		}
		suffix := row.Key[len(prefix):]
		var rowBytes uint64
		if q.reserveWorkspace != nil {
			rowBytes = uint64(cap(row.Key)) + uint64(cap(row.Value))
			// A plain term decodes to one string. A zero escape requires
			// an additional decoder buffer while building that string.
			n := bytes.IndexByte(suffix, 0)
			width := uint64(len(suffix))
			if n >= 0 && n+1 < len(suffix) && suffix[n+1] == 0 {
				width = uint64(n)
			} else {
				width *= 2
			}
			if err := q.admitWorkspace(rowBytes + width); err != nil {
				return err
			}
		}
		candidate, err := (tarp.OrderedStringCodec{}).Decode(suffix)
		if err != nil || candidate == "" {
			return diskInvalid("malformed dictionary key")
		}
		if q.reserveWorkspace != nil {
			q.planningBytes += rowBytes + uint64(len(candidate))
		}
		retained, err := visit(candidate, row.Value)
		if q.reserveWorkspace != nil {
			q.planningBytes -= rowBytes
			if !retained {
				q.planningBytes -= uint64(len(candidate))
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (q *diskQuery) expansionRows(prefix []byte) iter.Seq2[tarp.Entry, error] {
	if q.reserveWorkspace == nil {
		return diskRange(q.work.ctx, q.snap, prefix)
	}
	lower, upper := tarp.PrefixRange(prefix)
	keys := tarpstorage.SearchRecords.Keys(q.work.ctx, q.snap, lower, upper, func(width int) error {
		return q.admitWorkspace(2 * uint64(width))
	})
	return func(yield func(tarp.Entry, error) bool) {
		for key, err := range keys {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			// A dictionary scan verifies each DATA record even on a cache hit.
			value, err := q.readAdmittedTermValue(key, true)
			if errors.Is(err, tarp.ErrNotFound) {
				err = diskInvalid("missing published dictionary row")
			}
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			if !yield(tarp.Entry{Key: key, Value: value}, nil) {
				return
			}
		}
	}
}

type diskFuzzyScratch struct {
	query     []rune
	candidate []rune
	rows      []int
	bytes     uint64
}

func (s *diskFuzzyScratch) distance(q *diskQuery, query, candidate string, queryRunes, fuzziness int) (int, bool, error) {
	width := queryRunes + fuzziness + 1
	if s.query == nil {
		if q.reserveWorkspace != nil {
			s.bytes = 4*uint64(queryRunes+width-1) + 2*uint64(width)*uint64(unsafe.Sizeof(int(0)))
			if err := q.retainPlanning(s.bytes); err != nil {
				s.bytes = 0
				return 0, false, err
			}
		}
		s.query = []rune(query)
		s.candidate = make([]rune, 0, width-1)
		s.rows = make([]int, 2*width)
	}
	s.candidate = s.candidate[:0]
	for _, r := range candidate {
		s.candidate = append(s.candidate, r)
	}
	return editDistanceWithinRowsTracked(s.query, s.candidate, fuzziness, s.rows[:width], s.rows[width:], q.work)
}
