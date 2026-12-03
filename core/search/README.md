# Search

This package owns full-text document analysis, indexing, and ranking.
Normalizers, tokenizers, and token filters compose into an `Analyzer`.
The shared analysis configuration prepares document and query tokens for
the RAM and disk indexes. Ranking combines postings and candidate
constraints through the selected `Scorer`.

Analysis uses `golang.org/x/text`, postings use RoaringBitmap, and the
disk index uses Tarp. [GraphCache](../graphcache/) integrates search
with graph mutations. [Server query execution](../../server/internal/query/)
consumes bounded search results, and [Relevance](relevance/) checks ranking
against versioned corpora.
