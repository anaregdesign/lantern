# GraphStore row runs

`Sorter` coalesces edits by byte key and keeps the newest edit per key. It
keeps a bounded in-memory plan, spills sorted runs to temporary files, and
merges those runs into a rewindable sequence. The platform-specific file
helpers keep scratch files unnamed or unlinked. `Close` releases owned files.

GraphStore supplies the context, scratch directory, and row-size limit. It
consumes the sorted plan under its existing writer lock and controls
publication. Row runs use the shared invalid-row error and Go's filesystem
and I/O primitives. Linux also uses `golang.org/x/sys/unix`.
[GraphStore](../../) [Row codec](../rowcodec/)
