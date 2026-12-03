# `snapshotedge`

Validates consecutive native Snapshot Edge Source frames. `Sequence` retains
the unfinished Edge header and uses it to verify continuity and completion
across frame boundaries.

The implementation uses generated `pb` messages and Protobuf equality.
Receipt graph validation and the peer Snapshot consumer use the sequence
checker for split Edge Sources.
[Receipt Snapshot validation](../dataruntime/internal/receiptsnapshot/README.md)
[Replication](../../replication/README.md)
