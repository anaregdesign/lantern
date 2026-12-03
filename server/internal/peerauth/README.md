# `peerauth`

Owns workload TLS authentication, signed fixed membership verification,
monotonic membership and control floors, and admission against trusted time.
The admission layer combines the current verified material with request or
stream lifetime constraints.

The package uses Core's mutation origin and private-file utilities, the Server
Keyspace format, and the shared stream interruption capability. Replication,
data runtime and security consume verified membership and peer admission.
[Mutation log](../../../core/mutationlog/README.md)
[Keyspace](../keyspace/README.md) [Stream cancellation](../streamcancel/README.md)
[Replication](../../replication/README.md) [Security](../security/README.md)
