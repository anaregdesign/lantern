# queryscope

This package owns immutable projected key ranges for graph queries.
`view.go` validates and detaches ordered ranges and intersects them with a
binary prefix or scan cursor. `edge_filter.go` adds directed endpoint and
rectangle constraints to a view. Both use the same range validation rules.
A nil view leaves a query unrestricted.

GraphCache binds these views to request context and uses them for radix
scans. Its stored traversal reader applies the same view before reading
graph rows. The queryscope package depends on the Go standard library.
