# `prototime`

Converts optional Protobuf expiration timestamps to domain times. The checked
conversion validates explicit values and rejects an explicit Go zero time,
reserving that sentinel for an omitted deadline. The HLC encoder preserves
the absence of an unset hybrid timestamp.

The implementation uses `time` and Protobuf's timestamp type. Data execution,
graph storage, backup, replication and receipt Snapshot validation share these
checks.
[Data runtime](../dataruntime/README.md) [Graph storage](../graphstorage/README.md)
[Backup](../../backup/README.md) [Replication](../../replication/README.md)
