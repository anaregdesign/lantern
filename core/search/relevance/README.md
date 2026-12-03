# Search relevance

The corpus code loads judgment data and adapts a
[Search](../) `Searcher` to ranked document IDs. The metrics code compares
ranked IDs with judgments using NDCG, reciprocal rank, and recall.
Baseline code validates and reads stored comparison runs. Search
quality tests use the package to measure retrieval against these corpora.
