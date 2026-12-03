# Pinned graph queries

`Traversal` reads an immutable graph cut supplied by GraphCache or the server.
`reader.go` owns storage charging, topology checks, and liveness-aware row
iteration on that cut. Neighbor, PageRank, community, and degree methods
materialize their results using those same reader methods.

GraphStore provides typed, ordered rows. Query scope restricts eligible
vertices and both edge endpoints before loading their values. The traversal
and ranking packages supply graph algorithms and result selection. The
caller owns the read cut and supplies its visibility and work limits.
[GraphStore](../../../graphstore/) · [Query scope](../queryscope/) ·
[Traversal](../../../graph/traversal/) · [Ranking](../ranking/)
