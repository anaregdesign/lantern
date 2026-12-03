package ranking

import (
	"math"

	"github.com/anaregdesign/lantern/core/search"
)

// EdgeWeighting selects the transform applied to a raw edge weight BEFORE the
// directional per-hop top/bottom-k prune (#410, #800). It replaces the
// historical tfidf bool threaded through the Neighbor* surface so a third
// strategy — and any future one — is a single enum arm rather than another
// boolean parameter.
type EdgeWeighting uint8

const (
	// WeightingRaw uses the live additive edge weight verbatim.
	WeightingRaw EdgeWeighting = iota
	// WeightingTFIDF applies the crude hub-suppressor w / log2(1 + df(head)).
	// It is cheap and O(1) per edge but corpus-size-blind; kept alongside
	// BM25 for its distinct, faster semantics.
	WeightingTFIDF
	// WeightingBM25 re-scores with Okapi BM25 over the per-vertex out-edge
	// distribution: TF = the live edge weight, DF = df(head) (distinct tails
	// into head), N = number of tails, DocLen = the tail's out-degree, and
	// AvgLen = mean out-degree. It runs through the shared search.BM25Score
	// kernel so graph edge weighting stays numerically identical to full-text
	// SearchVertices ranking, adding TF saturation, document-length
	// normalization, and a real N-aware IDF that TFIDF lacks.
	WeightingBM25
)

// ScoreEdge applies the selected weighting to one live edge.
func ScoreEdge(weighting EdgeWeighting, sum float32, df, docLen, bm25N int, bm25AvgLen float64) float32 {
	switch weighting {
	case WeightingTFIDF:
		return sum / float32(math.Log2(1+float64(df)))
	case WeightingBM25:
		return float32(search.BM25Score(
			float64(sum), bm25AvgLen,
			df, bm25N, docLen,
			search.DefaultBM25K1, search.DefaultBM25B,
		))
	default: // WeightingRaw
		return sum
	}
}
