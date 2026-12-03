# Stored Graph topology

`stats.go` defines retained Edge totals and per-Vertex incoming and outgoing
counts. `Changes` derives the counts from final incoming Edge row edits on
one pinned cut. `build.go` rebuilds the same projection by merging the ordered
primary and incoming Edge keys.

The package uses [rowcodec](../rowcodec/) for physical keys and
Tarp for pinned reads. [GraphStore](../../) supplies the cut and writer,
owns the generation, and publishes the projection with the corresponding
Graph changes. GraphCache consumes the typed counts through GraphStore.
