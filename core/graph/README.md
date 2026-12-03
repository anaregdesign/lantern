# Graph

`Graph` defines the reusable in-memory Vertex and directed Edge model and
graph algorithms. Traversal in `model.go` uses [sets](../collection/set/)
for membership and [priority queues](../collection/pq/) for ranked
expansion. `edge_summary.go` defines the live, ordered fold of Edge
contributions.

[GraphCache](../graphcache/) and [GraphStore](../graphstore/) share the
Edge model and summary rules. [Server data execution](../../server/internal/dataruntime/)
invokes graph algorithms for admitted queries.
