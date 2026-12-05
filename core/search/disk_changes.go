package search

import (
	"bytes"
	"errors"
	"iter"
	"math"
	"strings"

	"github.com/anaregdesign/lantern/core/search/internal/analysis"
	"github.com/anaregdesign/tarp"
)

const maxDiskChangedDocuments = 4096

type diskOverlayTerm struct {
	df       [numDocumentFields]int
	postings []diskPosting
}

func (q *diskQuery) applyChanges(changes iter.Seq2[DiskDocument, error]) error {
	return q.applyPostimages(changes, false)
}

func (q *diskQuery) applyPostimages(changes iter.Seq2[DiskDocument, error], ordered bool) error {
	if changes == nil {
		return nil
	}
	var previous string
	nextID := q.index.footer.Documents
	analyzer, _ := q.index.config.analyzer.(analysis.WorkspaceDocumentAnalyzer)
	var workspace *preparationWorkspace
	if q.reserveWorkspace != nil && analyzer != nil {
		workspace = &preparationWorkspace{reserve: q.admitWorkspace, analyzer: analyzer}
	}
	for input, streamErr := range changes {
		if streamErr != nil {
			return streamErr
		}
		if err := q.work.visit(WorkChangeVisits, 1); err != nil {
			return err
		}
		if len(input.Key) > diskMaxKeyBytes || !ordered && input.Key <= previous {
			return diskInvalid("invalid or unordered changed document")
		}
		if !ordered {
			previous = input.Key
		}
		if err := q.applyPostimage(input, &nextID, workspace); err != nil {
			return err
		}
		if q.capacityOnly && q.reserveWorkspace != nil {
			// A pull of either source must overlap the retained overlay,
			// not the last document's finished preparation or input row.
			if err := q.admitWorkspace(0); err != nil {
				return err
			}
		}
	}
	return q.work.check()
}

func (q *diskQuery) applyPostimage(input DiskDocument, nextID *uint64, workspace *preparationWorkspace) error {
	if err := q.excludeByKey(input.Key); err != nil {
		return err
	}
	if input.Document == nil || !expirationLiveAt(input.Expiration, q.now) {
		return nil
	}
	if workspace != nil {
		*workspace = preparationWorkspace{reserve: workspace.reserve, analyzer: workspace.analyzer}
	}
	prepared, _, err := prepareDocumentInWorkspace(q.index.config, input.Document, workspace)
	if err != nil || prepared.postings == 0 {
		return err
	}
	if *nextID == math.MaxUint64 {
		return diskInvalid("overlay document ID exhausted")
	}
	*nextID++
	if workspace != nil {
		q.preparedBytes = workspace.prepared
	}
	err = q.addChangedDocument(*nextID, input, prepared)
	q.preparedBytes = 0
	return err
}

func (q *diskQuery) excludeByKey(key string) error {
	if q.reserveWorkspace != nil {
		if err := q.admitWorkspace(diskTupleKeyWork(key)); err != nil {
			return err
		}
	}
	encoded := diskKey(q.index.base, diskDocKeyRow, key)
	value, err := q.readAdmittedValue(encoded, diskSliceBytes(encoded), q.admitWorkspace)
	if errors.Is(err, tarp.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	d := diskDecoder{data: value}
	id := d.number()
	if !d.success() || id == 0 || id > q.index.footer.Documents {
		return diskInvalid("invalid reverse document reference")
	}
	return q.excludeStoredDocument(id, func(_ diskDocValue, storedKey []byte) error {
		if string(storedKey) != key {
			return diskInvalid("reverse document reference does not match its key")
		}
		return nil
	})
}

func (q *diskQuery) addChangedDocument(id uint64, input DiskDocument, prepared PreparedDocument) error {
	if err := q.reserveOverlay(128 + len(input.Key)); err != nil {
		return err
	}
	if q.overlay.addedDocs == nil {
		q.overlay.addedDocs = make(map[uint64]diskDocValue)
		q.overlay.terms = make(map[Token]*diskOverlayTerm)
	}
	doc := diskDocValue{key: strings.Clone(input.Key), expiration: input.Expiration}
	if q.keepVersions {
		if len(input.Version) > diskMaxKeyBytes {
			return diskInvalid("invalid changed document version")
		}
		if err := q.reserveOverlay(len(input.Version)); err != nil {
			return err
		}
		doc.version = bytes.Clone(input.Version)
	}
	for class, analyzed := range prepared.classes {
		doc.lengths[class] = analyzed.fieldLengths
		for field, length := range analyzed.fieldLengths {
			if length == 0 {
				continue
			}
			stats := &q.stats[class][field]
			if uint64(length) > math.MaxInt-stats.Length {
				return diskInvalid("overlay corpus length exhausted")
			}
			stats.Count++
			stats.Length += uint64(length)
		}
		for _, term := range analyzed.terms {
			for field, occurrence := range term.fields {
				if occurrence.frequency != 0 {
					doc.terms[class][field]++
				}
			}
			if err := q.addChangedPosting(id, TokenClass(class), term); err != nil {
				return err
			}
		}
	}
	if q.reserveWorkspace != nil && !q.keepVersions && !q.capacityOnly {
		extra := uint64(64)
		if q.overlay.addedKeys == nil {
			extra += 512
		}
		if err := q.admitWorkspace(extra); err != nil {
			return err
		}
		if q.overlay.addedKeys == nil {
			q.overlay.addedKeys = make(map[string]struct{})
		}
		q.overlay.addedKeys[doc.key] = struct{}{}
	}
	q.overlay.addedDocs[id] = doc
	return nil
}

func (q *diskQuery) addChangedPosting(id uint64, class TokenClass, term preparedTerm) error {
	if err := q.reserveOverlay(256); err != nil {
		return err
	}
	token := Token{Class: class, Term: term.term}
	entry := q.overlay.terms[token]
	if entry == nil {
		if err := q.reserveOverlay(64 + len(term.term)); err != nil {
			return err
		}
		entry = &diskOverlayTerm{}
		token.Term = strings.Clone(term.term)
		q.overlay.terms[token] = entry
	}
	posting := diskPosting{id: id}
	for field, occurrence := range term.fields {
		if occurrence.frequency == 0 {
			continue
		}
		if err := q.work.visit(WorkPostingVisits, 1); err != nil {
			return err
		}
		if err := q.capacity.addPosting(uint64(len(occurrence.positions))); err != nil {
			return err
		}
		entry.df[field]++
		if len(occurrence.positions) > diskQueryOverlayBytes/8 {
			return &BudgetExceededError{Kind: WorkDiskReadBytes, Limit: diskQueryOverlayBytes}
		}
		if err := q.reserveOverlayPositions(8 * len(occurrence.positions)); err != nil {
			return err
		}
		if q.capacityOnly {
			continue
		}
		posting.frequency[field] = clampTF(occurrence.frequency)
		if len(occurrence.positions) != 0 {
			if posting.overlay == nil {
				posting.overlay = new([numDocumentFields][]uint64)
			}
			posting.positions[field] = uint64(len(occurrence.positions))
			posting.overlay[field] = occurrence.positions
		}
	}
	if !q.capacityOnly {
		entry.postings = append(entry.postings, posting)
	}
	return nil
}

func (q *diskQuery) reserveOverlayPositions(size int) error {
	if q.capacityOnly {
		// Keep the logical overlay cap without quoting positions after
		// preparation: capacity mode never retains their backing.
		if err := q.countOverlay(size); err != nil {
			return err
		}
		q.overlay.positionBytes += size
		return nil
	}
	if q.preparedBytes != 0 {
		// The overlay borrows the already admitted slice, not a second copy.
		q.preparedBytes -= uint64(size)
		q.overlay.positionBytes += size
	}
	return q.reserveOverlay(size)
}
