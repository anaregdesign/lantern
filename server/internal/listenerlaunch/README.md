# `listenerlaunch`

Owns the native parent/child listener reservation protocol. The protocol
encodes readiness and adoption messages, and the owner reserves and
transfers the expected socket bindings.

The Go standard library supplies network, context and stream operations.
The Server and native authentication fixture use the same reservation
protocol, with provider construction accepting the already-admitted sockets.
[Server command](../../cmd/README.md) [Native fixture](../../cmd/authfixture/README.md)
[Provider](../../provider/README.md)
