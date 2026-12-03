# Pub/sub

`Topic` owns the topic lifecycle and publishes to its `Subscription`
instances. Each subscription owns its delivery and queueing. Message
ordering is implemented in `heap.go`; metrics observe the topic and
subscription lifecycle.

The package uses [model/function](../../model/function/) for callbacks.
[Server metrics](../../../server/metrics/) adapt its observations.
