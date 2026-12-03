# contribid

This internal SDK package generates the automatic, per-call contribution IDs
used by `WithIdempotentAdds`. Each generator owns a random nonce and reserves
sequence numbers atomically. The wire layout and reservation across the
65,536-ID boundary are covered by the tests in this package.

The [SDK client package](../../) is the only consumer. Both `Lantern` and
`Failover` reserve IDs before splitting a logical Add into requests, then pass
the resulting bytes to the existing request builders. The generator uses the
Go standard library.
