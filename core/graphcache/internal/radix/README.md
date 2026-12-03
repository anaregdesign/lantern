# Radix tree

This internal package maintains a concurrency-safe, path-compressed index
over byte strings. `tree.go` owns the tree, node representation, and
mutation. `walk.go` implements ordered prefix and range traversal over
those nodes, pruning unreachable subtrees before invoking the visitor.

The tree uses the standard library. [GraphCache](../../) uses it for
Vertex keys and per-tail Edge head keys. GraphCache acquires its own lock
before updating indexes and supplies already-computed visibility bounds.
Tree visitors run under the tree read lock.
