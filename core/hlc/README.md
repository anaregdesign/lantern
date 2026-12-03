# Hybrid logical clock

`Timestamp` defines ordering and `Clock` issues or observes timestamps
using a caller-supplied physical time source. The restore-floor stage
coordinates publishing a restored floor with its caller's state changes.

The package uses the standard library. [GraphCache](../graphcache/),
[GraphStore](../graphstore/), [MutationLog](../mutationlog/), and
[MutationReceipt](../mutationreceipt/) use the same timestamp contract.
Server data execution and replication also consume it.
