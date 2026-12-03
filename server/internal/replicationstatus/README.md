# `replicationstatus`

Owns error details shared by the peer Snapshot producer and consumer. The
helpers encode and recognize replication gap and recovery statuses with
Connect and Protobuf RPC details.

The data runtime returns these statuses when producing a stream, and peer
replication uses them to schedule recovery.
[Data runtime](../dataruntime/README.md) [Replication](../../replication/README.md)
