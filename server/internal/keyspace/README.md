# `keyspace`

Owns the Server's logical and physical key representations, format identifiers,
and validation of physical identity fields in Protobuf graph messages. The
message check walks field descriptors and reuses the same key decoder used by
individual identities.

The package uses the Go standard library and Protobuf reflection. Data
execution, peer authentication, replication, security and backup use it at
the boundary between logical authorization and physical storage.
[Data runtime](../dataruntime/README.md) [Peer authentication](../peerauth/README.md)
[Replication](../../replication/README.md) [Security](../security/README.md)
