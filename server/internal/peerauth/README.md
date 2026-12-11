# `peerauth`

Owns workload TLS authentication, signed fixed membership verification,
monotonic membership and control floors, and admission against trusted time.
The admission layer combines the current verified material with request or
stream lifetime constraints.

Data membership carries a signed cohort revision and a separate short lease
version. The cohort digest binds the deployment domain and the entire ordered
workload roster. A normal lease renewal preserves that digest. An operator
transition uses a higher cohort revision for any change in membership,
including a return to an earlier roster. The store persists the signed
checkpoint before replacing admissions, so a receiver can detect the change
after missing intermediate leases or restarting. Data checkpoints require
signed data membership format v2. Control membership keeps its own format.

The package uses Core's mutation origin and private-file utilities, the Server
Keyspace format, and the shared stream interruption capability. Replication,
data runtime and security consume verified membership and peer admission.
[Mutation log](../../../core/mutationlog/README.md)
[Keyspace](../keyspace/README.md) [Stream cancellation](../streamcancel/README.md)
[Replication](../../replication/README.md) [Security](../security/README.md)
