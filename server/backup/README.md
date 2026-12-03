# `backup`

Owns private physical Tarp recovery points, receipt baseline archives, and the
staging and verification of incoming receipt Snapshots. The archive codec
encodes and verifies the stored representation. The installer uses the
validated archive to build a candidate through the runtime's install contract.

The package uses Tarp and Core graph, HLC and receipt types. It calls
`dataruntime` for receipt Snapshot validation and supplies the archive codec
and source interfaces defined there. For catch-up it uses replication state
and streams. The provider and command composition supply storage paths and
lifecycle. [Data runtime](../internal/dataruntime/README.md)
[Replication](../replication/README.md) [Provider](../provider/README.md)
