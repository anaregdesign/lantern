package analysis

// termsOf extracts each token's Term, preserving order, so analyzer,
// tokenizer, and filter tests can compare against a plain []string.
func termsOf(tokens []Token) []string {
	out := make([]string, len(tokens))
	for i, t := range tokens {
		out[i] = t.Term
	}
	return out
}
