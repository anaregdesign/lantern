# GraphStore

GraphStore owns the durable ordered representation of Vertices, Edges,
contributions, and service records. `DB` in `db.go` owns transactions and
pinned read views. `Generation` in `generation.go` owns isolated staging and
publication. `Rows` in `rows.go` binds the caller's typed key and value codecs
to ordered row lookups, scans, and edits.

- The row codec defines the physical key, timestamp, expiration, and ordered
  Source fields. The typed row APIs supply the logical keys and values.
  [Row codec](internal/rowcodec/)
- An `LGS8` Vertex header owns expiration, HLC and the size and SHA-256 of its
  separate application payload. Both rows share a transaction and key
  identity. A checked header lookup proves the attached key exists on the
  same cut. Full reads and staged or startup recovery also hash the attachment
  and validate its application codec.
- One reserved service family holds bounded D4 retirement cells for the
  selected generation. Native Snapshot installers write and merge cells on
  the hidden generation before the Graph, Origin and application selector.
  Each D4 family has 65,536 buckets. The native open path requires `LGS8`.
  Its manifest carries an immutable opaque node binding. Lantern Server owns
  the application meaning and checks for this binding.
- Oversized atomic updates consume rewindable, coalesced row runs.
  GraphStore holds the write gate through staging and publication and
  owns the outcome of each commit. [Row runs](internal/rowrun/)
- The durable topology projection derives structural counts from the
  primary and incoming Edge rows on one pinned cut.
  [Stored topology](internal/topology/)
- The selected Edge header identifies its Source incarnation and revision.
  A large structural retirement records its old scope in the ordered ledger
  and removes the logical Edge before deleting its physical Sources. GraphStore
  verifies the ledger and drains one scope at a time in bounded pages across
  generation selection and reopen. A pinned earlier cut keeps its Source view.

GraphStore uses the [Tarp storage options](../storage/tarp/) with Full
validation on open. When restoring with explicit budgets, use the same budgets
for the destination open. GraphStore also uses the shared TTL rule from Cache, logical Edge identities
and folds from Graph, and causal timestamps from HLC. GraphCache orchestrates
live mutation admission and residency above the durable APIs. Server storage,
backup, and replication consume pinned views through these APIs. Public Edge
reads and stored logical Backup fold through the certified Source order, with
bounded Source processing on the pinned cut.
[Cache](../cache/) [Graph](../graph/) [HLC](../hlc/)
[GraphCache](../graphcache/) [Graph package boundaries](../README.md#graph-package-boundaries)
