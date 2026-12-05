package search

import (
	"errors"
	"math"
	"unicode/utf8"
	"unsafe"

	"github.com/anaregdesign/lantern/core/search/internal/analysis"
)

// PreparationBoundedDocument supplies allocation-free bounds before a lazy
// projection runs. Bytes bounds its source and projected UTF-8; fields bounds
// field instances, including empty ones. Implementations are trusted just as
// Document.String is; this does not constrain arbitrary user callback code.
type PreparationBoundedDocument interface {
	Document
	PreparationSizeHint() (bytes, fields int)
}

// WorkspaceFieldedDocument admits its lazy field projection before allocation
// and reports the bytes still owned by the projected fields on return.
type WorkspaceFieldedDocument interface {
	PreparationBoundedDocument
	FieldedDocument
	SearchFieldsWithWorkspace(reserve func(uint64) error) ([]DocumentField, uint64, error)
}

var ErrPreparationScratch = errors.New("search: preparation scratch budget exhausted or unbounded projection")

const (
	preparationFixedBytes   = 1024
	preparationPerInputByte = 2048
	preparationPerField     = 128
)

// PrepareWithScratchLimit is the opt-in bounded counterpart of Prepare. It
// reserves a conservative representation bound before projection or analysis,
// then uses the same analyzer and prepared-document implementation. Ordinary
// Prepare pays no accounting cost. The returned charge includes temporary and
// retained preparation storage; it is an accounting bound, not a Go RSS limit.
// Only the built-in production analyzer has a certified amplification bound.
func (idx *InvertedIndex[S, D]) PrepareWithScratchLimit(doc D, remaining uint64) (PreparedDocument, uint64, error) {
	if !analysis.IsProductionAnalyzer(idx.analyzer) {
		return PreparedDocument{}, 0, ErrPreparationScratch
	}
	charge, err := preparationScratchCharge(doc, remaining)
	if err != nil {
		return PreparedDocument{}, 0, err
	}
	prepared, _, err := idx.Prepare(doc)
	return prepared, charge, err
}

func preparationScratchCharge(doc Document, remaining uint64) (uint64, error) {
	bytes, fields, ok := preparationSizeHint(doc)
	if !ok || bytes < 0 || fields < 0 {
		return 0, ErrPreparationScratch
	}
	// Width/NFC/case folding and the production bigram channel are bounded
	// expansions. Reserve normalization/projection buffers, token and occurrence
	// arrays, terms, positions and growth slack together. Counting all sources
	// at their worst representation deliberately overcounts repeated terms.
	if remaining < preparationFixedBytes || uint64(bytes) > (remaining-preparationFixedBytes)/preparationPerInputByte {
		return 0, ErrPreparationScratch
	}
	charge := preparationFixedBytes + uint64(bytes)*preparationPerInputByte
	if uint64(fields) > (remaining-charge)/preparationPerField {
		return 0, ErrPreparationScratch
	}
	return charge + uint64(fields)*preparationPerField, nil
}

func preparationSizeHint(doc Document) (bytes, fields int, ok bool) {
	switch value := doc.(type) {
	case PreparationBoundedDocument:
		bytes, fields = value.PreparationSizeHint()
	case Text:
		bytes, fields = len(value), 1
	case Bytes:
		bytes, fields = len(value), 1
	case Fields:
		fields = len(value)
		for _, field := range value {
			if len(field.Text) > int(^uint(0)>>1)-bytes {
				return 0, 0, false
			}
			bytes += len(field.Text)
		}
	case Int, Uint, Float, Bool, Time, Duration:
		bytes, fields = 128, 1
	default:
		return 0, 0, false
	}
	return bytes, fields, true
}

type preparationWorkspace struct {
	reserve     func(uint64) error
	analyzer    analysis.WorkspaceDocumentAnalyzer
	projection  uint64
	occurrences uint64
	text        uint64
	prepared    uint64
}

func (w *preparationWorkspace) admit(extra uint64) error {
	return w.reserve(w.projection + w.occurrences + w.text + extra)
}

func (w *preparationWorkspace) project(doc Document) ([]DocumentField, error) {
	if projector, ok := doc.(WorkspaceFieldedDocument); ok {
		fields, retained, err := projector.SearchFieldsWithWorkspace(w.reserve)
		w.projection = retained
		return fields, err
	}
	const fieldSlot = uint64(unsafe.Sizeof(DocumentField{}))
	// Already-projected fields and plain strings keep their caller's backing.
	var peak uint64
	switch value := doc.(type) {
	case Fields:
		return value, nil
	case Text:
		peak = fieldSlot
	case Bytes:
		peak = fieldSlot
		if utf8.Valid(value) {
			peak += uint64(len(value))
		}
	case Int, Uint, Float, Bool, Time, Duration:
		peak = fieldSlot + 128
	default:
		// An opaque but bounded projection still needs the existing certified
		// escape hatch. Production Vertices provide their own tighter quote.
		var err error
		peak, err = preparationScratchCharge(doc, math.MaxUint64)
		if err != nil {
			return nil, err
		}
	}
	if err := w.reserve(peak); err != nil {
		return nil, err
	}
	var fields []DocumentField
	if fielded, ok := doc.(FieldedDocument); ok {
		fields = fielded.SearchFields()
	} else {
		fields = []DocumentField{{ID: FieldDefault, Text: doc.String()}}
	}
	w.projection = diskSliceBytes(fields)
	if _, borrowed := doc.(Text); !borrowed {
		for _, field := range fields {
			w.projection += uint64(len(field.Text))
		}
	}
	return fields, nil
}

func (w *preparationWorkspace) growOccurrences(items []preparedOccurrence, tokens []Token, maxTokens int) ([]preparedOccurrence, error) {
	needed := len(items) + len(tokens)
	if needed <= cap(items) {
		return items, nil
	}
	capacity := max(needed, 2*cap(items))
	if maxTokens > 0 {
		capacity = min(capacity, maxTokens)
	}
	backing := uint64(capacity) * uint64(unsafe.Sizeof(preparedOccurrence{}))
	if err := w.admit(backing + diskSliceBytes(tokens)); err != nil {
		return nil, err
	}
	grown := make([]preparedOccurrence, len(items), capacity)
	copy(grown, items)
	w.occurrences = backing
	return grown, nil
}

func (w *preparationWorkspace) admitPrepared(terms, positions int) error {
	w.projection = 0 // The last field has been analyzed.
	bytes := uint64(terms)*uint64(unsafe.Sizeof(preparedTerm{})) + 8*uint64(positions)
	if err := w.admit(bytes); err != nil {
		return err
	}
	w.prepared = w.text + bytes // Occurrences end when preparation returns.
	return nil
}
