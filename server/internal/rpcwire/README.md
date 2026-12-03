# `rpcwire`

Owns the Server's strict Protobuf JSON codec and bounded Connect error detail
encoding, along with the mapping from context errors to Connect codes. Connection and message handling stay with callers. The helpers
enforce the same encoding constraints on each transport path.

The implementation uses Connect and Protobuf encoding. Provider installs the
codec, and the security transport and query engine use the relevant helpers.
[Provider](../../provider/README.md) [Security transport](../securitytransport/README.md)
[Query](../query/README.md)
