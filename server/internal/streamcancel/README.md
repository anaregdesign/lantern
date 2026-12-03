# `streamcancel`

Carries a stream owner's interruption callback through `context.Context`.
The package defines the context boundary and uses the Go standard library.

The Server HTTP lifecycle supplies the interruption callback and peer
admission invokes it when the stream's authority ends. A bounded public
logical Backup also passes its transport deadline through this context so
the Connect adapter can honor an earlier protocol deadline.
[Service](../../service/README.md) [Peer authentication](../peerauth/README.md)
