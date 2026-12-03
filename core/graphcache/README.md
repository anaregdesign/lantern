# GraphCache

`GraphCache`, defined in `cache.go`, coordinates TTL-aware Vertices, directed
Edges, causal state, and derived indexes. It owns mutation staging and
publication across these components. `doc.go` records the lock order.
[Graph package boundaries](../README.md#graph-package-boundaries)

- Vertex residency uses Cache. Mutations intern endpoint keys in the
  dictionary before updating affected buckets and indexes. [Cache](../cache/)
- `edge.go` owns adjacency and reads on `edgeCache`.
  `edge_cache_mutation.go` owns Add, Put, Delete, and sweep.
  `weight.go` owns the lifetime and fold of one Edge bucket, using Graph's
  fold semantics. `storage_weight.go` binds the bucket to durable
  contribution readers. [Graph](../graph/)
- The Vertex index and each tail's head index use the radix tree.
  GraphCache binds the caller's admitted query scope, applies it to
  projected keys, and publishes the derived indexes. [Query scope](internal/queryscope/) ·
  [Radix tree](internal/radix/)
- RAM traversal supplies live, admitted adjacency to the shared graph
  algorithms. The pinned query reader supplies it from an immutable
  GraphStore cut and owns row budgets, topology checks, and result
  materialization. The two paths share ranking. [Graph traversal](../graph/traversal/) ·
  [Pinned graph queries](internal/storedquery/) · [Ranking](internal/ranking/)
- Durable mutations and recovery operate through typed GraphStore rows and
  cut APIs. GraphCache owns the choice and publication of staged graph
  effects. HLC supplies causal timestamps, and Search supplies indexing
  and scoring. [GraphStore](../graphstore/) · [HLC](../hlc/) · [Search](../search/)

Server data execution and provider code compose GraphCache. Replication
and backup consume its validated graph state.
