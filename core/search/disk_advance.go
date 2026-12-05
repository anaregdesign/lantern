package search

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/search/internal/analysis"
	"github.com/anaregdesign/tarp"
)

// AdvanceDiskBase materializes a verified source suffix and due TTLs with one
// atomic Tarp batch. The caller serializes index writers and publishes the
// returned handle in the same ownership scope used for new Search captures.
// A reader already inside a Tarp Snapshot retains the previous complete view.
// A bounded-work rejection publishes nothing. Reopen and check the exact
// certified footer after an uncertain Tarp commit before retrying.
func (idx *DiskIndex) AdvanceDiskBase(ctx context.Context, source DiskSource, changes iter.Seq2[DiskDocument, error], budget Budget) (*DiskIndex, error) {
	return idx.advanceDiskBase(ctx, source, changes, budget, nil)
}

// AdvanceDiskBaseWithWorkspace uses the rebuild workspace ceiling for the
// live preparation, overlay, posting rewrites and their input reads, plan and
// staged writes. A workspace refusal is ErrBudgetExceeded and leaves the
// existing footer intact so the caller may rebuild. Other source reads and row
// encoding, and Tarp Apply, retain their own limits. Analyzers without a
// workspace contract use AdvanceDiskBase.
func (idx *DiskIndex) AdvanceDiskBaseWithWorkspace(ctx context.Context, source DiskSource, changes iter.Seq2[DiskDocument, error], budget Budget) (*DiskIndex, error) {
	if _, ok := idx.config.analyzer.(analysis.WorkspaceDocumentAnalyzer); !ok {
		return idx.AdvanceDiskBase(ctx, source, changes, budget)
	}
	current, err := idx.advanceDiskBase(ctx, source, changes, budget, newDiskMaintenanceReserve(idx.config.limits.MaxDocumentBytes))
	if errors.Is(err, ErrPreparationScratch) {
		return nil, errors.Join(ErrBudgetExceeded, err)
	}
	return current, err
}

func (idx *DiskIndex) advanceDiskBase(ctx context.Context, source DiskSource, changes iter.Seq2[DiskDocument, error], budget Budget, reserve func(uint64) error) (*DiskIndex, error) {
	old := idx.footer.Source
	if !validDiskSource(source) || old.Store != source.Store || old.Corpus != source.Corpus ||
		old.Fingerprint != source.Fingerprint || old.Epoch != source.Epoch || source.Sequence < old.Sequence ||
		source.Watermark.Before(old.Watermark) || (source.Sequence == old.Sequence && source.Digest != old.Digest) ||
		(source.Sequence > old.Sequence && changes == nil) {
		return nil, diskInvalid("incompatible source advancement")
	}
	if sameDiskSource(old, source) && changes == nil {
		return idx, nil
	}
	budget = diskBoundBudget(budget)
	work := newWorkTracker(ctx, budget)
	ctx = work.ctx
	snap, err := idx.db.Snapshot()
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	q := &diskQuery{
		index: idx, snap: snap, work: work, now: source.Watermark,
		stats: idx.footer.Stats, capacity: idx.footer.Capacity, keepVersions: true, reserveWorkspace: reserve,
	}
	stored, err := q.required(diskKey(idx.base, diskFooterRow))
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(stored, idx.seal) {
		return nil, diskInvalid("cannot advance a superseded disk view")
	}
	if err := q.applyChanges(changes); err != nil {
		return nil, err
	}
	if source.Sequence == old.Sequence && q.work.stats.ChangeVisits != 0 {
		return nil, diskInvalid("changed documents without a new source publication")
	}
	if sameDiskSource(old, source) {
		return idx, nil
	}
	if err := q.applyDueDeadlines(); err != nil {
		return nil, err
	}

	p := &diskAdvancePlan{
		query: q, rows: make(map[string]diskAdvanceRow), terms: make(map[Token]*diskTermRewrite),
		footer: idx.footer,
	}
	p.footer.Source, p.footer.Stats = source, q.stats
	for id := range q.overlay.addedDocs {
		p.footer.Documents = max(p.footer.Documents, id)
	}
	p.footer.LiveDocuments, p.footer.Deadlines, err = q.effectiveDocumentCounts()
	if err != nil {
		return nil, err
	}
	p.footer.Capacity, err = q.effectiveCapacity()
	if err != nil {
		return nil, err
	}
	if err := p.footer.validateCapacity(); err != nil {
		return nil, err
	}
	if err := p.footer.Capacity.validateLimits(idx.config.limits); err != nil {
		return nil, err
	}
	if err := p.prepare(); err != nil {
		return nil, err
	}
	return p.publish(ctx)
}

type diskAdvanceRow struct {
	value  []byte
	remove bool
}

type diskAdvancePlan struct {
	query         *diskQuery
	rows          map[string]diskAdvanceRow
	terms         map[Token]*diskTermRewrite
	footer        diskFooter
	bytes         int
	stagedBytes   uint64
	inputKeyBytes uint64 // scan bounds and owned key during the row callback
}

func (p *diskAdvancePlan) admitWorkspace(planned int, staged, input uint64) error {
	// The existing plan census includes payload and per-row metadata.
	// Leave room for backing growth and the ordered key vector as well.
	plan := 2 * uint64(planned)
	if staged > math.MaxUint64-plan || input > math.MaxUint64-plan-staged {
		return ErrPreparationScratch
	}
	return p.query.admitWorkspace(plan + staged + input)
}

func (p *diskAdvancePlan) admitInput(bytes uint64) error {
	return p.admitWorkspace(p.bytes, p.stagedBytes, p.inputKeyBytes+bytes)
}

func (p *diskAdvancePlan) reserve(size int) error {
	if size < 0 || size > diskBuildBatchBytes-p.bytes {
		return &BudgetExceededError{Kind: WorkDiskReadBytes, Limit: diskBuildBatchBytes}
	}
	if err := p.admitWorkspace(p.bytes+size, p.stagedBytes, p.inputKeyBytes); err != nil {
		return err
	}
	p.bytes += size
	return nil
}

func (p *diskAdvancePlan) reserveRow(key []byte, size int) error {
	if err := p.query.work.check(); err != nil {
		return err
	}
	return p.reserve(len(key) + size + 64)
}

func (p *diskAdvancePlan) row(key, value []byte, remove bool) error {
	if err := p.reserveRow(key, len(value)); err != nil {
		return err
	}
	p.rows[string(key)] = diskAdvanceRow{value: value, remove: remove}
	return nil
}

func (p *diskAdvancePlan) encodedRow(key []byte, size int, encode func([]byte) []byte) error {
	if err := p.reserveRow(key, size); err != nil {
		return err
	}
	p.rows[string(key)] = diskAdvanceRow{value: encode(make([]byte, 0, size))}
	return nil
}

func (p *diskAdvancePlan) prepare() error {
	q := p.query
	for id := range q.overlay.excluded {
		if err := p.removeDocument(id); err != nil {
			return err
		}
	}
	for id, doc := range q.overlay.addedDocs {
		if err := p.addDocument(id, doc); err != nil {
			return err
		}
	}
	for token := range q.overlay.terms {
		p.term(token)
	}
	for token, plan := range p.terms {
		if err := p.writeTerm(token, plan); err != nil {
			return err
		}
		// The final encoded rows stay in the atomic batch plan. The forward
		// references and decoded posting blocks belonged only to this term.
		delete(p.terms, token)
		p.bytes -= plan.scratchBytes
	}
	for class, stats := range q.stats {
		for field, s := range stats {
			if s == q.index.footer.Stats[class][field] {
				continue
			}
			value := appendDiskNumber(appendDiskNumber(nil, s.Count), s.Length)
			if err := p.row(diskKey(p.footer.Base, diskStatsRow, uint8(class), uint8(field)), value, false); err != nil {
				return err
			}
		}
	}
	return p.findFirstDeadline()
}

func (p *diskAdvancePlan) addDocument(id uint64, doc diskDocValue) error {
	base := p.footer.Base
	if err := p.row(diskKey(base, diskDocIDRow, id), encodeDiskDoc(doc), false); err != nil {
		return err
	}
	if err := p.row(diskKey(base, diskDocKeyRow, doc.key), appendDiskNumber(nil, id), false); err != nil {
		return err
	}
	if !doc.expiration.IsZero() {
		return p.row(diskKey(base, diskDeadlineRow, doc.expiration, id), doc.version, false)
	}
	return nil
}

func (p *diskAdvancePlan) inputRows(lower, upper []byte, opts ...tarp.ScanOption) iter.Seq2[tarp.Entry, error] {
	q := p.query
	if q.reserveWorkspace == nil {
		return q.snap.ScanRange(q.work.ctx, lower, upper, opts...)
	}
	return func(yield func(tarp.Entry, error) bool) {
		bounds := diskSliceBytes(lower) + diskSliceBytes(upper) + uint64(len(lower)+len(upper))
		if err := p.admitInput(bounds); err != nil {
			yield(tarp.Entry{}, err)
			return
		}
		keys := q.snap.KeysRangeWithAdmission(q.work.ctx, lower, upper, func(width int) error {
			// Cover key reconstruction as well as the lookup that precedes value admission.
			return p.admitInput(bounds + 2*uint64(width))
		}, opts...)
		for key, err := range keys {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			keyBytes := bounds + diskSliceBytes(key)
			value, err := q.snap.GetDataWithAdmission(q.work.ctx, key, func(width int64) error {
				// The read holds the lookup string and may verify a separate DATA key.
				return p.admitInput(keyBytes + 2*uint64(len(key)) + 2*uint64(width))
			})
			if errors.Is(err, tarp.ErrNotFound) {
				err = diskInvalid("missing advance input row")
			}
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			p.inputKeyBytes = keyBytes
			more := yield(tarp.Entry{Key: key, Value: value}, nil)
			p.inputKeyBytes = 0
			if !more {
				return
			}
		}
	}
}

func (p *diskAdvancePlan) removeDocument(id uint64) error {
	q := p.query
	base := p.footer.Base
	doc, err := q.document(id, "")
	if err != nil {
		return err
	}
	if err := p.row(diskKey(base, diskDocIDRow, id), nil, true); err != nil {
		return err
	}
	if err := p.row(diskKey(base, diskDocKeyRow, doc.key), nil, true); err != nil {
		return err
	}
	if !doc.expiration.IsZero() {
		if err := p.row(diskKey(base, diskDeadlineRow, doc.expiration, id), nil, true); err != nil {
			return err
		}
	}
	prefix, upper := tarp.PrefixRange(diskKey(base, diskForwardRow, id))
	for row, err := range p.inputRows(prefix, upper) {
		if err != nil {
			return err
		}
		if err := q.work.visit(WorkDiskReadBytes, int64(len(row.Key)+len(row.Value))); err != nil {
			return err
		}
		encoded := row.Key[len(prefix):]
		if q.reserveWorkspace != nil {
			// An escaped term may allocate both a decoded buffer and a string.
			if err := p.admitInput(diskSliceBytes(row.Value) + 2*uint64(len(encoded))); err != nil {
				return err
			}
		}
		suffix, err := diskForwardCodec.Decode(encoded)
		if err != nil || int(suffix.Class) >= numTokenClasses || suffix.Term == "" {
			return diskInvalid("malformed forward term reference")
		}
		token := Token{Class: TokenClass(suffix.Class), Term: suffix.Term}
		// The plan owns the encoded posting and, for the first removal of
		// a term, the decoded term key.
		size := 64 + len(row.Value)
		term := p.terms[token]
		if q.reserveWorkspace != nil && term == nil {
			size += len(token.Term)
		}
		if err := p.reserve(size); err != nil {
			return err
		}
		if term == nil {
			term = p.term(token)
		}
		term.scratchBytes += size
		// Transfer the owned DATA bytes directly to the plan.
		term.removals = append(term.removals, diskPostingRemoval{id: id, forward: row.Value})
	}
	return nil
}

func (p *diskAdvancePlan) findFirstDeadline() error {
	q := p.query
	var first time.Time
	for _, doc := range q.overlay.addedDocs {
		if !doc.expiration.IsZero() && (first.IsZero() || doc.expiration.Before(first)) {
			first = doc.expiration
		}
	}
	prefix := diskKey(p.footer.Base, diskDeadlineRow)
	for row, err := range diskRange(q.work.ctx, q.snap, prefix) {
		if err != nil {
			return err
		}
		if err := q.work.visit(WorkDiskReadBytes, int64(len(row.Key)+len(row.Value))); err != nil {
			return err
		}
		if len(row.Key) != len(prefix)+20 {
			return diskInvalid("malformed expiry key")
		}
		id := binary.BigEndian.Uint64(row.Key[len(prefix)+12:])
		if _, removed := q.overlay.excluded[id]; removed {
			continue
		}
		expiration, err := (tarp.OrderedTimeCodec{}).Decode(row.Key[len(prefix) : len(prefix)+12])
		if err != nil || !expiration.After(p.footer.Source.Watermark) || id == 0 || id > q.index.footer.Documents {
			return diskInvalid("invalid remaining deadline")
		}
		if first.IsZero() || expiration.Before(first) {
			first = expiration
		}
		break
	}
	p.footer.FirstDeadline = first
	return nil
}

type diskAdvanceChange struct {
	key []byte
	diskAdvanceRow
	foundInSnapshot bool
}

// All changed documents get fresh IDs above the old high-water mark. Old
// forward rows therefore precede every new forward row in encoded order.
// Recover their deletes from the same pinned snapshot, keeping only their
// document IDs for the merge with the other planned rows.
func (p *diskAdvancePlan) orderedChanges() iter.Seq2[diskAdvanceChange, error] {
	return func(yield func(diskAdvanceChange, error) bool) {
		q := p.query
		removedBytes := 8 * len(q.overlay.excluded)
		if err := p.reserve(removedBytes); err != nil {
			yield(diskAdvanceChange{}, err)
			return
		}
		defer func() { p.bytes -= removedBytes }()
		keys := make([]string, 0, len(p.rows))
		for key := range p.rows {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		split, _ := slices.BinarySearch(keys, string(diskKey(p.footer.Base, diskForwardRow)))
		planned := func(keys []string) bool {
			for _, key := range keys {
				if !yield(diskAdvanceChange{key: []byte(key), diskAdvanceRow: p.rows[key]}, nil) {
					return false
				}
			}
			return true
		}
		if !planned(keys[:split]) {
			return
		}
		removed := make([]uint64, 0, len(q.overlay.excluded))
		for id := range q.overlay.excluded {
			removed = append(removed, id)
		}
		slices.Sort(removed)
		for _, id := range removed {
			lower, upper := tarp.PrefixRange(diskKey(p.footer.Base, diskForwardRow, id))
			// Reverify the old DATA while streaming its deletes from the pinned cut.
			for row, err := range p.inputRows(lower, upper) {
				if err == nil {
					err = q.work.visit(WorkDiskReadBytes, int64(len(row.Key)+len(row.Value)))
				}
				if err != nil {
					yield(diskAdvanceChange{}, err)
					return
				}
				if !yield(diskAdvanceChange{key: row.Key, diskAdvanceRow: diskAdvanceRow{remove: true}, foundInSnapshot: true}, nil) {
					return
				}
			}
		}
		for change, err := range p.newForwardRows() {
			if !yield(change, err) || err != nil {
				return
			}
		}
		planned(keys[split:])
	}
}

// newForwardRows emits the new forward family in ordered tuple order.
// The advance owns the normalized overlay postings. Only references are
// sorted here, after all the per-term rewrite scratch has been released.
func (p *diskAdvancePlan) newForwardRows() iter.Seq2[diskAdvanceChange, error] {
	return func(yield func(diskAdvanceChange, error) bool) {
		type ref struct {
			token   Token
			posting *diskPosting
		}
		var n int
		for _, term := range p.query.overlay.terms {
			n += len(term.postings)
		}
		// A token (string header and class) and posting pointer use at most
		// 32 bytes per reference on supported architectures.
		refBytes := 32 * n
		if err := p.reserve(refBytes); err != nil {
			yield(diskAdvanceChange{}, err)
			return
		}
		defer func() { p.bytes -= refBytes }()
		refs := make([]ref, 0, n)
		for token, term := range p.query.overlay.terms {
			for i := range term.postings {
				refs = append(refs, ref{token, &term.postings[i]})
			}
		}
		slices.SortFunc(refs, func(a, b ref) int {
			if a.posting.id != b.posting.id {
				return cmp.Compare(a.posting.id, b.posting.id)
			}
			if a.token.Class != b.token.Class {
				return cmp.Compare(a.token.Class, b.token.Class)
			}
			return cmp.Compare(a.token.Term, b.token.Term)
		})
		for _, r := range refs {
			key := diskKey(p.footer.Base, diskForwardRow, r.posting.id, uint8(r.token.Class), r.token.Term)
			width := diskPostingSize(*r.posting)
			size := 64 + len(key) + width
			if err := p.reserve(size); err != nil {
				yield(diskAdvanceChange{}, err)
				return
			}
			row := diskAdvanceRow{value: encodeDiskPosting(make([]byte, 0, width), *r.posting)}
			more := yield(diskAdvanceChange{key: key, diskAdvanceRow: row}, nil)
			p.bytes -= size
			if !more {
				return
			}
		}
	}
}

func (p *diskAdvancePlan) publish(ctx context.Context) (*DiskIndex, error) {
	idx := p.query.index
	var batch tarp.WriteBatch
	sizer := idx.db.WriteBatchSizer()
	var payload uint64
	stage := func(key, value []byte, remove bool) error {
		size := uint64(len(key)) + uint64(len(value))
		if err := sizer.Add(uint64(len(key)), uint64(len(value))); err != nil {
			return errors.Join(ErrBudgetExceeded, err)
		}
		if p.query.reserveWorkspace != nil {
			if size > math.MaxUint64-payload {
				return ErrPreparationScratch
			}
			next, err := diskBatchWorkspaceBytes(payload+size, batch.Len()+1)
			if err != nil {
				return err
			}
			if err := p.admitWorkspace(p.bytes, next, p.inputKeyBytes); err != nil {
				return err
			}
			payload += size
			p.stagedBytes = next
		}
		if remove {
			batch.Delete(key)
		} else {
			batch.Put(key, value)
		}
		return nil
	}
	digest := sha256.New()
	digest.Write(idx.footer.Digest[:])
	for change, err := range p.orderedChanges() {
		if err != nil {
			return nil, err
		}
		key := change.key
		if !change.foundInSnapshot {
			_, err = p.query.read(key)
		}
		switch {
		case errors.Is(err, tarp.ErrNotFound):
			if change.remove || p.footer.Records == math.MaxUint64 {
				return nil, diskInvalid("invalid index row transition")
			}
			p.footer.Records++
		case err != nil:
			return nil, err
		case change.remove:
			if p.footer.Records == 0 {
				return nil, diskInvalid("index row count underflow")
			}
			p.footer.Records--
		}
		if err := stage(key, change.value, change.remove); err != nil {
			return nil, err
		}
		var frame [20]byte
		framing := appendDiskNumber(frame[:0], uint64(len(key)))
		framing = appendDiskNumber(framing, uint64(len(change.value)))
		digest.Write(framing)
		digest.Write(key)
		if change.remove {
			digest.Write([]byte{1})
		} else {
			digest.Write([]byte{0})
			digest.Write(change.value)
		}
	}
	// Only the atomic batch and footer remain after the ordered streams end.
	p.query.overlay = diskQueryOverlay{}
	p.rows, p.terms, p.bytes = nil, nil, 0
	p.footer.Digest = [32]byte(digest.Sum(nil))
	seal, err := json.Marshal(p.footer)
	if err != nil {
		return nil, err
	}
	key := diskKey(idx.base, diskFooterRow)
	if err := stage(key, seal, false); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := idx.db.Apply(&batch); err != nil {
		return nil, err
	}
	return &DiskIndex{db: idx.db, base: idx.base, footer: p.footer, config: idx.config, seal: seal, readers: idx.readers}, nil
}
