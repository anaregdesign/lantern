# `edgeweight`

Defines the finite-weight check for Edge Put bases and Add contributions
using Go's floating-point limits. Callers apply their own rules for derived
aggregates and authoritative receipt results.

Data execution and peer replication apply the checks on writes, Snapshot
emission or validation, and replay. Provider uses them for request validation.
[Data runtime](../dataruntime/README.md) [Replication](../../replication/README.md)
[Provider](../../provider/README.md)
