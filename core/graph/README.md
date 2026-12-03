# Graph

`model.go` defines the detached in-memory Graph and its connected-graph,
directed spanning-tree, and shortest-path methods. The algorithms use
Core sets and priority queues. [Sets](../collection/set/)
[Priority queues](../collection/pq/)

`edge_summary.go` defines logical Edge identity, live values, and the shared
contribution fold. GraphCache and GraphStore both use these rules on the
sources selected by their respective views. Shared PageRank and Community
calculation consumes prepared adjacency through a data-source callback.
[Traversal](traversal/) [GraphCache](../graphcache/) [GraphStore](../graphstore/)
[Graph package boundaries](../README.md#graph-package-boundaries)
