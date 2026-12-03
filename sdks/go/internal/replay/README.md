# replay

This internal SDK package owns the bounded retry loop and the eligibility
rules for replaying protobuf requests. `policy.go` owns defaults, Connect
error classification, delay, and cancellation. `request.go` classifies
requests according to their protobuf type and, where applicable, their
mutation options.

The [client package](../../) translates its public RetryPolicy options into
a replay Policy and owns SDK method classification and receipt continuity.
[Dispatch](../dispatch/) uses the request classification and retry loop
for ordinary unary calls and owns sticky endpoint selection. The failover and
receipt paths use the same retry loop. The replay package imports the Go
standard library, Connect, and the generated Lantern protobuf messages.
