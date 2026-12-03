# Data execution ownership

The Server runtime owns one recovered graph and its serving surfaces (#1987, #1988, #2298).

The [durable memory inventory](durable-memory-ownership.md) lists the current
owners, lifetimes, and accounting gaps for the #2415 and #2416 migration.

## Boundary

`internal/dataruntime` owns the in-process data executor and replication
producer. Keep the graph, WAL/HLC/origin state, receipt coordinators,
publication certificates and faults, Snapshot admission/install/capture/tails,
and durable startup/recovery together. Moving just `ServingRuntime` or the
capture value types would leave two owners or require callbacks into service.

`service` owns Connect request/response wrapping, content-type and header
handling, transport interruption, and the HTTP listener lifecycle. It consumes
the executor; it cannot access its private backend, Store, locks or fault flags.
The executor keeps the existing typed protobuf operation API and error codes.
Public logical/physical mapping, authorization and Snapshot wait/recheck belong
to its public-operation entry point, outside Connect wrappers. Existing service
construction names may delegate to the executor for in-process consumers.

Dependency direction is provider -> service + dataruntime + backup/metrics;
service -> dataruntime; backup -> dataruntime; dataruntime -> core/pb and existing
lower-level internal packages. Dataruntime imports neither service nor backup.
Backup retains its small source/install/legacy consumer interfaces. Its codec
implements the runtime's baseline contract. Metrics already uses callbacks and
query observations without importing service; retain those contracts.

## Identity and publication

Opening the Tarp database recovers the graph, relay, HLC, origin tracker and
optional receipt ledger. `ServingRuntime.Executor()` and `Replication()`
assemble the primary pair once and return the same pair on every call. The
executor owns publication, Snapshot admission and pending work. The peer
surface shares the executor's origin tracker.

Installation checks the supplied pair against this live owner, certifies
retained and receiver-local frames against the configured limit, and binds
the private receipt coordinator and Snapshot producer. Backup certification
binds the exact whole-state source. Public receipt activation requires all
three proofs on the same recovered generation. Closing the owner stops its
workers and releases the durable store.

`Executor.ReceiptWholeStateSource()` retrieves the source from the bound
coordinator. Calling it changes neither capability nor admission. Its captures
own their returned bytes. Standalone executors and peer observers used by
embedded callers or tests have separate identities and cannot certify a
production runtime.

A receipt mutation retains operation admission -> exclusive publication cut ->
exclusive receipt-origin cut -> Store transaction -> graph transaction -> origin
stage -> Log commit. The post-ring callback publishes Store -> graph -> origin
while Log excludes readers and the outer gates are held. Legacy graph-first
WAL failures retain the original mutation for append-only repair; indeterminate
receipt commits remain fail-stop. A closed CDC fault channel is never reused.

Baseline installation retains exclusive operation admission. Prepare sidecars
outside the publication cut and retry drift at most three times. The final cut
retains publication -> receipt-origin -> Store snapshot -> retired catalog ->
graph -> origin -> HLC -> Log boundary, with the existing callback release order
HLC -> origin -> graph -> retired -> Store. Keep rejection, panic, uncertain WAL,
committed cleanup and restart/fresh-restore behavior unchanged.

## Reads, Snapshot and callbacks

Snapshot admission/verified finish retain install custody -> exclusive
Snapshot-read latch -> checked publication gate. Recheck original authority and
context after waiting. Completion belongs to one admitted attempt; rejected or
unverified finish never clears its fault.

Graph-only Snapshot stages its origin union by merging the incoming cutoffs
with ordered origin rows from the reserved active Tarp cut. Two fixed-size
row buffers bound its row workspace, and only actual frontier advances retain
undo state. The serving origin tracker stages those advances before selector
publication and releases them in the Log boundary callback. A refused selector
restores the tracker to its prior values. Old readers retain their original pin.

`PeerStatus` and a healthy local Subscribe resume cursor enumerate ordered
Tarp origin rows from a pinned publication cut. The manifest must agree with
the captured relay tip and the origin rows must satisfy its count and profile.
During a publication fault, the local recovery cursor takes the last published
positions from the serving origin tracker. This lets recovery retry an operation
whose durable rows may already be ahead of process-visible publication.

Healthy peer mutation admission proves the requested origin on that durable
cut before acknowledging a duplicate or reserving pending work. The live
mirror checks the durable position and distinguishes a new origin from a
missing published row. Once admitted, a writer drains from the proved frontier
and advances one position per successful publication. Graph-first WAL repair
uses its original process-visible frontier until the append completes.

Public reads hold the shared Snapshot-read latch and compare fresh pointer
certificates around detached captures, with three bounded attempts then the
shared committed fallback. Never replace pointer proof with numeric generation
alone. Capture graph/receipt/retired/origin/log/HLC and the WAL witness at one
committed cut; clone returned values before releasing it. Reserve Snapshot tails
at that cut and preserve bounded lifetime and failure cleanup.

Fresh GraphOnly disk Search certifies its Graph and derived index pins under
the shared publication gate, then ranks once and detaches full Vertices while
holding the Snapshot-read latch. It releases the disk reader before rechecking
storage and publication faults. A fault that was repaired during ranking still
refuses the result. A refresh wait releases both Graph latches before selecting
a new pair.

Publication observers run after gate release and cannot re-enter the owner.
Scrapes read atomic waiter counters without acquiring the publication gate.
Capture callbacks cannot re-enter the owner or retain mutable state. Preserve
existing callback ordering and resource shutdown joins.

## Public graph read contract

Vertex Get, value and key Scan, Count, Edge Get and Scan, Degree and Illuminate
use [graphread](../server/internal/application/graphread/). The caller lends an
admitted view for each attempt. The application returns detached results and
continuation positions from the successful attempt. A Vertex prefix Delete dry
run shares the Count path and supplies its victim limit.

The durable Degree and Illuminate adapters visit the ordered topology under
the borrowed cut and require the certified Source fold for each live Edge they
read. The admitted scope and work budget apply during the walk. Illuminate
reduces the detached result after releasing the cut.
On a durable runtime, Server status reads the retained Edge total from the
certified topology projection under its committed view.

The Executor still selects the certified prior or current cut for each
operation, checks publication and Snapshot ownership, and closes the view.
Namespace and policy admission, cursor validation and encoding, Protobuf
conversion and transport errors remain with their existing owners.

## Verification

Keep ownership, fault and concurrency tests next to their runtime component.
Exercise the actual h2c adapter when transport behavior changes. Choose the
checks that cover the changed contract under the repository's PR validation
workflow. Update named test selections when moving their packages.
