# GraphStore row runs

`Sorter` coalesces edits by byte key and keeps the newest edit per key. It
keeps a bounded in-memory plan, spills sorted runs to temporary files, and
merges those runs into a rewindable sequence. The platform-specific file
helpers keep scratch files unnamed or unlinked. `Close` releases owned files.
The ordinary GraphStore workspace reserves an aggregate file slot before
open. Carries above its binary stack merge into the top level, so a long
input stream can continue with a fixed number of open descriptors. The
workspace observes logical file lengths across inputs and outputs.

GraphStore supplies the context, scratch directory, and row-size limit. It
consumes the sorted plan under its existing writer lock and controls
publication. Row runs use the shared invalid-row error and Go's filesystem
and I/O primitives. Linux also uses `golang.org/x/sys/unix`.
[GraphStore](../../) [Row codec](../rowcodec/)
