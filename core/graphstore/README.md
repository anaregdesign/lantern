# GraphStore

GraphStore owns the durable ordered representation of Vertices, Edges,
contributions, and service records. `db.go` exposes the database and
reader boundaries. Row code owns key and value encoding. Generation,
Snapshot, and large-update code build and publish bounded storage changes
through those boundaries.

The package uses Tarp for storage, [Cache](../cache/) for the TTL rule,
[Graph](../graph/) for Edge summaries, and [HLC](../hlc/) for causal
timestamps. Linux staging uses `golang.org/x/sys/unix`.
[GraphCache](../graphcache/) coordinates mutations and residency above
these APIs. Server storage, backup, and replication compose GraphStore
with GraphCache.
