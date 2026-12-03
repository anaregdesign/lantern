# Search

This package owns full-text document analysis, indexing, and ranking.
The text analysis package owns normalization, tokenization, and filtering.
Its constructors are exposed through the Search package. [Text analysis](internal/analysis/)

The shared index configuration prepares document and query tokens for
the RAM and disk indexes. Ranking combines postings and candidate
constraints through the selected `Scorer`.

Postings use RoaringBitmap and the disk index uses Tarp. GraphCache
integrates search with graph mutations. Server query execution consumes
bounded search results, and the relevance package checks ranking against
versioned corpora. [GraphCache](../graphcache/) ·
[Server query execution](../../server/internal/query/) · [Relevance](relevance/)
