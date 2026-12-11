# `backup`

Owns private physical Tarp recovery points and staging and verification of
incoming Receipt Snapshots. The physical producer uses the GraphStore and
executor from one serving runtime. The Receipt codec hashes ordered records
from the sealed transfer and stages a candidate through the runtime's install
contract. Exact Original bytes are borrowed from the current row during this
pass, and wide resource keys are hashed in bounded fragments.

The package uses Tarp and Core graph, HLC and receipt types. It calls
`dataruntime` for Receipt Snapshot validation and supplies the baseline codec
and source interfaces defined there. For catch-up it uses replication state
and streams. The provider and command composition supply storage paths and
lifecycle. [Data runtime](../internal/dataruntime/README.md)
[Replication](../replication/README.md) [Provider](../provider/README.md)
