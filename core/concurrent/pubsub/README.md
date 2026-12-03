# Pub/sub

`Topic` owns the topic lifecycle and publishes to its `Subscription`
instances. Each subscription owns its delivery and queueing. Message
ordering is implemented in `heap.go`. Metrics observe the topic and
subscription lifecycle.

`Subscription` defines the callback signature used for message delivery.
[Server metrics](../../../server/metrics/) adapt its observations.
