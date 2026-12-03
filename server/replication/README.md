# `replication`

Owns outbound peer replication, bootstrap, peer discovery, catch-up and
anti-entropy. The pump drives peer Connect streams and applies accepted records
through its local applier interfaces. Snapshot consumers and transfer state
verify a peer cut before handing it to the graph or receipt installer.

The package uses generated peer Protobuf/Connect types and Core graph, store
and HLC values. It shares peer authentication, Keyspace, replication status
and Edge Source validation with the server side. Provider assembles the
transport and supplies the data runtime and backup implementations.
[Peer authentication](../internal/peerauth/README.md)
[Replication status](../internal/replicationstatus/README.md)
[Snapshot Edge Source sequence](../internal/snapshotedge/README.md)
[Data runtime](../internal/dataruntime/README.md) [Backup](../backup/README.md)
