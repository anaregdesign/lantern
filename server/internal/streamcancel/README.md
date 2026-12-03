# `streamcancel`

Carries a stream owner's interruption callback through `context.Context`.
The package defines the context boundary and uses the Go standard library.

The Server HTTP lifecycle supplies the callback and peer admission invokes it
when the stream's authority ends.
[Service](../../service/README.md) [Peer authentication](../peerauth/README.md)
