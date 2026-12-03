# GraphCache

`GraphCache`, defined in `cache.go`, owns the consistency boundary for
TTL-aware Vertices, directed Edges, and derived indexes. Its methods are
organized around batch operations, causality, Snapshot, traversal, and
durable storage. `doc.go` records the aggregate's locking and mutation order.

- Vertex residency uses [Cache](../cache/). Mutations intern endpoint keys
  in the dictionary before updating affected buckets and indexes.
- `edge.go` owns adjacency and read methods on `edgeCache`.
  `edge_cache_mutation.go` owns its Add, Put, Delete, and sweep methods.
  `weight.go` owns the lifetime and fold of one Edge bucket.
  `storage_weight.go` binds that bucket to durable contribution readers.
- The Vertex index and each tail's head index use [the radix tree](internal/radix/).
  GraphCache owns admission and index publication. It passes projected
  keys or precomputed bounds to the tree.
- Durable readers and mutations use [GraphStore](../graphstore/) and Tarp.
  Causal decisions use [HLC](../hlc/), and the shared Edge fold comes from
  [Graph](../graph/). Search uses [Search](../search/) and degree ranking
  uses the [bounded priority queue](../collection/pq/).

Server data execution and provider code compose GraphCache; replication
and backup consume its validated graph state.
