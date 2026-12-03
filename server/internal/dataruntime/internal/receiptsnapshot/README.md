# `receiptsnapshot`

Validates the graph body of a private receipt Snapshot. This package owns
canonical frame ordering, causal bounds, floor lookups, Vertex value and
expiration checks, Edge Source validation, and graph footer counts.
The data runtime supplies the detached frames or sealed `GraphSource` and
owns capture, publication, the receipt ledger and installation.
[Data runtime](../../README.md)

- `frame.go` checks Protobuf frame shape and is the source of frame identity
  and sort order. `graph.go` applies that order and composes the graph checks.
  [Protobuf schema](../../../protoschema/README.md)
- `causal.go` owns `CausalBounds` and wire HLC parsing. `floor.go` owns
  the ordered lookup used by the graph walk and Edge tombstone checks.
  `edge.go` checks each Edge's contribution and causal constraints. The
  graph walk uses the shared Edge Source sequence verifier for split frames.
  [Graph Edge source weights](../../../../../core/graph/README.md)
  [Snapshot Edge Source sequence](../../../snapshotedge/README.md)
- Inputs use generated `pb` messages and typed Core graph/floor/HLC values.
  Namespace, timestamp, and field checks use the corresponding Server helpers.
  The caller retains ownership of the admitted cutoff and all backing data.
  [Keyspace](../../../keyspace/README.md) [Protobuf time](../../../prototime/README.md)
  [Graph store](../../../../../core/graphstore/README.md)
  [HLC](../../../../../core/hlc/README.md)
