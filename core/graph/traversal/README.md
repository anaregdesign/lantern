# Graph traversal algorithms

This package implements bounded forward-push PageRank and conductance-based
community selection. PageRank reads weighted rows supplied by its caller,
charges work using a callback, and produces the estimated mass per key.
The community sweep uses that mass and the caller's ordered adjacency.

The algorithms use only the standard library. GraphCache and its durable
reader supply live, admitted adjacency from their selected cuts. The callers
own locking, visibility, storage budgets, and materializing returned graphs.
[GraphCache](../../graphcache/)
