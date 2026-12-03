# `dataruntime`

Owns the Server's data executor, committed publication cuts, graph and receipt
runtime, private replication producer, and Tarp recovery and installation.
Connect adapters and provider composition delegate to this package. Backup
supplies archives and install sources, and the replication package supplies
peer-consumption and transfer interfaces.
[Service](../../service/README.md) [Provider](../../provider/README.md)
[Backup](../../backup/README.md) [Replication](../../replication/README.md)

- `executor.go` defines the `Executor` and the ordinary graph RPCs. Focused
  files implement mixed mutations, vertex writes, queries and changes.
  Request boundaries obtain Security access, map storage identities with
  Keyspace, and use committed views for disclosure.
  [Security](../security/README.md) [Keyspace](../keyspace/README.md)
- The runtime and publication files coordinate Core graph, HLC, mutation log
  and receipt state. Tarp-backed files bind the same publication cut to native
  rows, replay and recovery. [Graph cache](../../../core/graphcache/README.md)
  [Graph store](../../../core/graphstore/README.md)
  [Graph storage](../graphstorage/README.md)
- Search supplies the query engine with an admitted, publication-aware reader.
  Receipt Snapshot orchestration owns capture metadata, origin and ledger
  checks, and source lifetime. It passes graph frames and sealed source
  iterators to the private graph validator.
  [Query](../query/README.md) [Receipt Snapshot validation](internal/receiptsnapshot/README.md)
