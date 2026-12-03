# `security`

Owns native authority, policy and sessions, admission, Prepare/Apply
operations, and the finite output contracts. Control workflow files evaluate
and certify changes. Persistence and materialization files hold the certified
state used by current-view and admission logic.

Authorization compilation, keyspace, operational policy and peer-authentication
types supply policy and trust primitives. Core HLC, mutation log and private
files supply replication and durable storage primitives. Authentication and
transport consume certified behavior, the data runtime captures admitted
access, and provider construction binds the production storage and network.
[Authorization](../authz/README.md) [Keyspace](../keyspace/README.md)
[Operational policy](../operationalpolicy/README.md) [Peer authentication](../peerauth/README.md)
[Authentication](../authn/README.md) [Security transport](../securitytransport/README.md)
[Data runtime](../dataruntime/README.md) [Provider](../../provider/README.md)

The native clock package supplies boot and sampler-bound monotonic facts and
bounded host-file reads. Security selects the production profile and owns
configured-source admission, DNS/NTP acquisition, interval math and the clock
owner. The same private adapter is used by normal and controlled test
composition. [Native time sampling](internal/nativetime/README.md)
