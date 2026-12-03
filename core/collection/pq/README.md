# Priority queues

This package supplies numeric-priority heaps and bounded top-k selection.
`Selection` in `map.go` builds on `PriorityQueue` in `pq.go` and
accepts the caller's tie-breaker so selection has a stable order.

The package uses the standard library. [Graph](../../graph/) uses the queue
for traversal, and [GraphCache](../../graphcache/) uses bounded selection
for degree ranking.
