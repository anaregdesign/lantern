# GraphStore row codec

This package owns ordered Graph row keys and their binary metadata layout.
`key.go` defines the row families and ordered tuples. `metadata.go` encodes the
HLC and expiration prefix. `source_order.go` defines the sortable contribution
row suffix. `read.go` decodes one row from a caller-supplied pinned Snapshot
and accounts for bytes when its caller provides a budget.

The codec uses Tarp's ordered key encoding and the Core HLC value. GraphStore
adapts logical keys and values to the format. The topology and row-run packages
share the same invalid-row error.
[GraphStore](../../) [HLC](../../../hlc/) [Topology](../topology/)
[Row runs](../rowrun/)
