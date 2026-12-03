# `snapshotgraph`

Projects an immutable graph image to Snapshot frames. `DetachedCut` and
`SendDetached` in `detached.go` emit a detached cut with graph header and
footer. `Native` in `native.go` reads one already-pinned native view using a
fixed expiration sample. Its Edge Source frame methods in `native_edge.go`
keep each part within the frame budget and retain canonical Source order.

The data runtime captures and releases the view, owns the publication and
receipt cuts, reserves the catch-up tail and orders the receipt stream.
It uses the same `Native` projection for receipt preflight and emission.
The native projection reads Core graph rows and uses the private Receipt
validator for admitted frame shapes and causal bounds. Dense Tarp Receipt
archive capture shares that projection, with a single frame per Edge and
the detached archive's frame limit. Its Graph, Receipt and Origin sections
come from the same pin. Standalone detached capture consumes Core graph
snapshots. Both paths use shared HLC and contribution ID codecs.
[Data runtime](../../README.md)
[Receipt Snapshot validation](../receiptsnapshot/README.md)
[Graph store](../../../../../core/graphstore/README.md)
[Graph cache](../../../../../core/graphcache/README.md)
[Protobuf time](../../../prototime/README.md) [RPC wire](../../../rpcwire/README.md)
