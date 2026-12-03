package search

import "github.com/anaregdesign/lantern/core/search/internal/analysis"

type (
	// Analyzer converts raw text into index terms.
	Analyzer = analysis.Analyzer
	// QueryAnalyzer lets an Analyzer emit different tokens for queries.
	QueryAnalyzer = analysis.QueryAnalyzer
	// AnalyzerFunc adapts a function to the Analyzer interface.
	AnalyzerFunc = analysis.AnalyzerFunc

	// Token is a term and its matching channel.
	Token = analysis.Token
	// TokenClass selects the primary or auxiliary matching channel.
	TokenClass = analysis.TokenClass
	// Tokenizer splits text into tokens.
	Tokenizer = analysis.Tokenizer
	// TokenizerFunc adapts a function to the Tokenizer interface.
	TokenizerFunc = analysis.TokenizerFunc
	// WhitespaceTokenizer splits text at Unicode whitespace.
	WhitespaceTokenizer = analysis.WhitespaceTokenizer
	// UnicodeTokenizer emits runs of Unicode letters and digits.
	UnicodeTokenizer = analysis.UnicodeTokenizer
	// NGramTokenizer emits sliding windows of runes.
	NGramTokenizer = analysis.NGramTokenizer
	// ScriptAwareTokenizer chooses primary tokens and auxiliary grams by script.
	ScriptAwareTokenizer = analysis.ScriptAwareTokenizer

	// Normalizer transforms text before tokenization.
	Normalizer = analysis.Normalizer
	// NormalizerFunc adapts a function to the Normalizer interface.
	NormalizerFunc = analysis.NormalizerFunc
	// LowercaseNormalizer lowercases Unicode letters.
	LowercaseNormalizer = analysis.LowercaseNormalizer
	// CaseFoldNormalizer applies Unicode case folding.
	CaseFoldNormalizer = analysis.CaseFoldNormalizer
	// CanonicalNormalizer applies Unicode NFC normalization.
	CanonicalNormalizer = analysis.CanonicalNormalizer
	// SpaceNormalizer collapses runs of Unicode whitespace.
	SpaceNormalizer = analysis.SpaceNormalizer
	// PunctuationNormalizer replaces punctuation and symbols with boundaries.
	PunctuationNormalizer = analysis.PunctuationNormalizer
	// SymbolPreservingPunctuationNormalizer replaces punctuation with boundaries and retains symbols.
	SymbolPreservingPunctuationNormalizer = analysis.SymbolPreservingPunctuationNormalizer
	// EmojiPresentationNormalizer removes emoji and text presentation selectors.
	EmojiPresentationNormalizer = analysis.EmojiPresentationNormalizer
	// DiacriticNormalizer removes Unicode nonspacing combining marks.
	DiacriticNormalizer = analysis.DiacriticNormalizer
	// WidthNormalizer folds full- and half-width Unicode variants.
	WidthNormalizer = analysis.WidthNormalizer
	// JSONStringValueNormalizer projects the string values of JSON objects and arrays.
	JSONStringValueNormalizer = analysis.JSONStringValueNormalizer

	// TokenFilter transforms or removes whole tokens.
	TokenFilter = analysis.TokenFilter
	// TokenFilterFunc adapts a function to the TokenFilter interface.
	TokenFilterFunc = analysis.TokenFilterFunc
	// LowercaseFilter lowercases each term.
	LowercaseFilter = analysis.LowercaseFilter
	// PunctuationFilter trims punctuation and symbols from term edges.
	PunctuationFilter = analysis.PunctuationFilter
	// EmptyTokenFilter removes empty terms.
	EmptyTokenFilter = analysis.EmptyTokenFilter
	// LengthFilter filters terms by rune count.
	LengthFilter = analysis.LengthFilter
	// StopWordFilter removes the configured terms.
	StopWordFilter = analysis.StopWordFilter
	// WhitespaceFilter removes terms that contain whitespace.
	WhitespaceFilter = analysis.WhitespaceFilter
)

const (
	// ClassWord is the primary matching channel and the default for custom analyzers.
	ClassWord = analysis.ClassWord
	// ClassGram is the auxiliary matching channel for intra-word grams.
	ClassGram = analysis.ClassGram

	numTokenClasses = int(ClassGram) + 1
)

// NewAnalyzer builds a pipeline with normalization, tokenization, and filtering
// in that order. The tokenizer must be non-nil.
func NewAnalyzer(normalizers []Normalizer, tokenizer Tokenizer, filters []TokenFilter) Analyzer {
	return analysis.NewAnalyzer(normalizers, tokenizer, filters)
}

// NewNGramAnalyzer lowercases text and emits overlapping n-rune windows.
// Values of n below one produce unigrams.
func NewNGramAnalyzer(n int) Analyzer {
	return analysis.NewNGramAnalyzer(n)
}

// NewScriptAwareAnalyzer builds the mixed-script analysis used by Lantern.
// It emits words and auxiliary bigrams for space-delimited scripts and indexes
// bigrams as primary tokens for scripts such as Han and Kana.
func NewScriptAwareAnalyzer() Analyzer {
	return analysis.NewScriptAwareAnalyzer()
}

// NewStopWordFilter creates a filter for the supplied terms.
func NewStopWordFilter(words ...string) *StopWordFilter {
	return analysis.NewStopWordFilter(words...)
}
