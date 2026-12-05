package analysis

import (
	"strings"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/text/cases"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

// WorkspaceQueryAnalyzer admits analysis backing before allocation and
// reports the string backing shared by its returned tokens.
type WorkspaceQueryAnalyzer interface {
	AnalyzeQueryWithWorkspace(text string, reserve func(uint64) error) ([]Token, uint64, error)
}

func (a *scriptAwareAnalyzer) AnalyzeQueryWithWorkspace(text string, reserve func(uint64) error) ([]Token, uint64, error) {
	if strings.TrimSpace(text) == "" {
		return nil, 0, nil
	}
	runes, err := queryRunes(text, reserve)
	if err != nil {
		return nil, 0, err
	}
	tokenizer := a.pipeline.tokenizer.(ScriptAwareTokenizer)
	var base, recall, textBytes int
	tokenizer.visitTokens(runes, func(term []rune, class TokenClass) bool {
		base++
		for _, r := range term {
			textBytes += utf8.RuneLen(r)
		}
		if queryRecallGram(term, class) {
			recall++
		}
		return true
	})
	if base == 0 {
		return nil, 0, nil
	}
	if err := reserve(4*uint64(cap(runes)) + uint64(base+recall)*uint64(unsafe.Sizeof(Token{})) + uint64(textBytes)); err != nil {
		return nil, 0, err
	}
	tokens := make([]Token, base+recall)
	// All term strings refer to this one logical byte slab. Query-only grams
	// borrow the primary term's bytes rather than copying them.
	var backing strings.Builder
	backing.Grow(textBytes)
	i, j := 0, base
	tokenizer.visitTokens(runes, func(term []rune, class TokenClass) bool {
		start := backing.Len()
		for _, r := range term {
			backing.WriteRune(r)
		}
		value := backing.String()[start:]
		tokens[i] = Token{Term: value, Class: class}
		i++
		if queryRecallGram(term, class) {
			tokens[j] = Token{Term: value, Class: ClassGram}
			j++
		}
		return true
	})
	return tokens, uint64(textBytes), nil
}

func queryRecallGram(term []rune, class TokenClass) bool {
	return class == ClassWord && len(term) == 2 && (!isCJKPrimaryRune(term[0]) || !isCJKPrimaryRune(term[1]))
}

func queryRunes(text string, reserve func(uint64) error) ([]rune, error) {
	if err := reserve(uint64(len(text))); err != nil {
		return nil, err
	}
	src := []byte(text)
	// Match the production pipeline. The three scalar cleanup stages below
	// can share the rune buffer; a space run is just a lexical boundary.
	for _, step := range [...]transform.SpanningTransformer{width.Fold, norm.NFC, cases.Fold()} {
		var err error
		src, err = transformQuery(src, step, reserve)
		if err != nil {
			return nil, err
		}
	}
	capacity := utf8.RuneCount(src)
	if err := reserve(uint64(cap(src)) + 4*uint64(capacity)); err != nil {
		return nil, err
	}
	runes := make([]rune, 0, capacity)
	for len(src) != 0 {
		r, n := utf8.DecodeRune(src)
		src = src[n:]
		switch {
		case r == '\ufe0e' || r == '\ufe0f':
			continue
		case unicode.IsPunct(r) || unicode.IsSpace(r):
			if len(runes) == 0 || runes[len(runes)-1] == ' ' {
				continue
			}
			r = ' '
		}
		runes = append(runes, r)
	}
	if len(runes) != 0 && runes[len(runes)-1] == ' ' {
		runes = runes[:len(runes)-1]
	}
	return runes, nil
}

func transformQuery(src []byte, step transform.SpanningTransformer, reserve func(uint64) error) ([]byte, error) {
	if n, err := step.Span(src, true); n == len(src) && err == nil {
		return src, nil
	}
	step.Reset()
	var dst []byte
	var written, consumed int
	for {
		size := max(len(src), 2*len(dst))
		if err := reserve(uint64(cap(src)) + uint64(cap(dst)) + uint64(size)); err != nil {
			return nil, err
		}
		grown := make([]byte, size)
		copy(grown, dst[:written])
		dst = grown
		nDst, nSrc, err := step.Transform(dst[written:], src[consumed:], true)
		written += nDst
		consumed += nSrc
		switch err {
		case nil:
			return dst[:written], nil
		case transform.ErrShortDst:
			// A normalization segment may need more room than its output.
		default:
			return nil, err
		}
	}
}
