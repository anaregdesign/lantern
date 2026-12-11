# Data execution ownership

The Server runtime owns one recovered graph and its serving surfaces (#1987, #1988, #2298).
This page describes the current code paths. The [GraphStore specification](specification.md)
defines the target publication and recovery contract for #2415 and #2416.

The [durable memory inventory](durable-memory-ownership.md) lists the current
owners, lifetimes, and accounting gaps for the #2415 and #2416 migration.

Native recovery on Tarp v0.23.0 uses ordinary filesystem headroom. An exact
Full open is not public readiness: Lantern still persists owed expiry and
Receipt Clock/H and certifies the selected Relay, Origin and Search cuts
before exposing the corresponding serving surfaces. Inability to finish
recovery leaves startup unavailable. The shared scratch quota does not
fund these writes at zero free blocks or inodes.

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
The existing Go dependency check enforces these adapter boundaries for
production dataruntime. It also verifies that Core graph rules and the Server
graphread application depend only on logical graph and collection code plus the
standard library. Dataruntime's external tests can use Backup for fixtures.

The [Go module boundary gate](../tests/integration/module_boundary_gate_test.go)
rejects direct production `server/replication` imports of `core/graphstore`,
`core/storage/tarp`, and `github.com/anaregdesign/tarp`, including subpackages.
The peer workflow uses runtime and transport contracts for physical storage
work. Generic `core/storage/scratch`, explicit GraphCache Snapshot compatibility,
and test fixtures remain outside this guard.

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

On the certified serving cut, ordinary local and peer Vertex Put and exact
Delete in GraphOnly, as well as the staged Receipt-backed Vertex paths,
share the same publication owner. Local and peer GraphOnly writes can use it
with other work awaiting repair when every outstanding Original is proved
disjoint from their Vertex keys and incident Edges. Core prepares the ordered
decisions and keeps a reversible Graph stage under the writer cut. The public
response keeps every request slot, ordinary relay indexes cover the accepted
slots, and Receipt evidence preserves the original request indexes. A local
Receipt call owns one immutable Vertex per original slot and shares it with
accepted live evidence.
Tarp writes Graph, the applicable Receipt rows, Origin/HLC, relay and the
Search journal on the same cut. Repeated preparation uses the same owned
decision. Visibility releases after the Log installs the entry.

A definitely refused staged GraphOnly local Vertex write rolls back without
creating a repair owner. Its peer counterpart leaves only the unapplied sender
Original queued. A disproved staged preimage does not authorize an applied-view
fallback on those cuts. An already applied Original keeps its accepted bytes,
HLC and repair preimage through TTL changes. Receipt
reservations roll back after a definite refusal. An indeterminate write fences
the runtime for durable recovery, as does an interruption between Tarp
selection and visibility release. Pending GraphOnly effects with overlapping
scope still use their ordered repair proof.

On a certified namespaced sparse Receipt cut, an ordinary local or peer Vertex Put
or exact Delete can also stage while an unrelated Original awaits repair.
The full fault-owner census must exclude the requested Vertex rows and
their incident Edge effects. Peer overlap is refused before the durable
remote clock is observed; admitted operations retain ordinary clock handling.
A definite WAL refusal leaves Graph, Origin and Relay unselected. The local
caller can retry as fresh work, and the peer keeps only its immutable delivery
queued. The earlier Original keeps its proof, and either operation can select
first. This does not admit shared-endpoint borrowing on Receipt cuts.

A certified ordinary local Vertex Put or exact Delete in GraphOnly or sparse
Receipt remains cancelable until the WAL attempt begins. Before then,
cancellation discards the reversible stage without selecting Graph, Origin
or Relay. An all-skipped conditional Put also observes cancellation. Once the
attempt begins, the publisher settles it independently of the request, as it
does for repair of an already applied Original.

Namespaced GraphOnly prefix Delete stages the ordered victims chosen
from the authorized Graph cut. A qualified overlap masks the earlier owned
Vertex absences before counting victims. A definitely refused certified
prefix stage, including one admitted during an unrelated repair, changes
neither the earlier Original nor the selected cut. A fresh retry counts its
own victims; its Relay mutation contains those exact Vertex keys. A peer
exact Delete stages the original slots it accepts under
replica ordering, including an empty Graph effect when all slots are
superseded. Both publish through the same owner as Vertex Put. Recovery of an
already applied Delete uses the original keys and floor deadline. The prefix
victim limit governs accepted work. Expired or unauthorized rows
visited during selection have their own scan cost.

When a protected Add has an exact applied Original, a certified Vertex cut
checks its retained Edge rows rather than all sender slots. Rejected slots
that own no rows do not force a fresh Put or Delete onto Graph-first repair.
A protected Source-only Original over selected headers leaves Vertex rows and
incidence unchanged. A point Vertex Put or Delete can stage on that cut
when dangling history is retained. The Add keeps its exact Source edits;
an Add that owns a new header or writes endpoint rows does not qualify.
A retained Contribution Delete proved to own only floors on absent pairs
does not prevent a staged Vertex Put on either endpoint. The Vertex writer
still checks the selected preimage and incidence; the C2 owner still holds
its own floor and repair dependency. A retained Source, terminal Append,
or pending topology edit does not qualify for this exception.

A singleton peer D3 can also stage a barrier over an earlier applied finite
Put on a certified isolated Vertex. The stage checks the selected payload
and zero incidence without adopting the earlier Put's Origin or Relay. A
definite refusal leaves that Put applied and the barrier delivery unapplied.
Either the earlier Put or a successful barrier retry can select first.

On certified GraphOnly cuts, a fresh ordinary Add stages its Source and
implicit endpoint edits against checked selected rows. The same publisher
handles qualified overlapping and disjoint Adds while other Originals await
repair. A definite refusal discards the stage without advancing Origin or
relay or changing the earlier applied effect. A peer retains only its
unapplied sender delivery. The same rule applies to a staged ordinary Add on a
certified namespaced Receipt cut, including a disjoint Add while an Original
remains applied. Receipt peer admission still maintains its separate clock
high-water. A peer Add without a disjoint endpoint proof on a dirty native
Receipt cut stays queued without advancing that clock or the selected cut.
After admission, a refused stage does not publish Graph effects, Origin or
Relay. An already applied renewal keeps its original expiry cut and row
digest, and repair verifies the selected rows and preserves Source order and
deadlines.

On a certified GraphOnly cut, a born-expired implicit Append to an
unprojected Edge can replace an elapsed, omitted finite endpoint without
writing a Source or changing incidence. A clean batch can combine these
endpoint edits with Source appends on other selected Edges in one typed
transaction. A new header can join with disjoint endpoints or share an
unchanged, live omitted endpoint with certified selected incidence. For a
finite shared endpoint, every new Source on the new header must expire no
later than the endpoint. The stage retains one exact predecessor for that
shared endpoint, leaves its Vertex row unchanged, and rechecks the original
degree before the new incidence is selected. A new header with a live
implicit Source can also share an elapsed endpoint when the endpoint-only
stage already proves its selected row and degree. The Vertex stage owns
one replacement for that key in request order. The new incidence does not
prove the old degree or require another promotion. Absence and first-incidence
proofs still use the same cut. This composition does not admit a missing
predecessor or borrow from a pending Original.
The Vertex stage checks the predecessor's payload, deadline,
HLC, floors and selected degree on one pin, once per shared endpoint, then
rechecks them before writing. Only the payload identity is retained across
those checks. The clean namespaced Receipt profile uses the same stage
and carries the exact Vertex header, including the attachment digest and
length, rather than loading the payload in the planner. Its writer rechecks
the header, floors and degree, then verifies one raw attachment at a time
against the header before writing any Graph rows; no predecessor payload
is decoded or retained in the plan. A definite refusal leaves the peer
delivery unapplied, not an applied Original for later repair. Only the
separate Receipt clock may advance. Full reopen can reclaim the elapsed
endpoint while preserving its HLC in the Vertex barrier; a shared endpoint
revived by a live Source keeps its new lifetime and the predecessor HLC.

For a staged ordinary Add, cancellation before the WAL attempt releases the
stage without selecting Graph, Origin or relay. It does not discard an
already-applied Original, or undo the separate Receipt peer clock write.
Once the WAL attempt begins, the publisher settles the durable outcome
independently of request cancellation.
Receipt-bearing peer Add shares the queue-owned original Edge, Contribution
IDs and Receipt data with its receiver decision. The receiver retains its own
accepted positions and detaches outward wire messages.

A disjoint ordinary Add can also revive an expired endpoint for a selected
Edge. It retains a compact predecessor consisting of the selected Vertex
header, causal floors and payload identity. Count one maximum encoded Vertex
row in the process budget for the exclusive writer's raw verification.
GraphStore checks the exact attachment size against its header, and the
operation retains only the verified identity across publication or repair.
The revived Vertex remains part of that Original if an independent
Contribution Delete retires its accepted Sources first.

A certified Contribution Delete may borrow the exact Source scope of an
applied ordinary Append and include disjoint settled victims in the same
transaction. A definite refusal rolls back its temporary Source fold and
causal edits, including a terminal fold over a previously acknowledged
retirement. It does not acquire a second repair owner. The Append can repair
before or after the Delete's next successful attempt, with its Original
unchanged in either order.

On a certified namespaced GraphOnly cut, the same stage can delete selected
Sources from one pending Append's unchanged cold bucket and write a floor
on one absent pair sharing an endpoint. It excludes the Append's accepted
Source IDs. One pin proves the exact Source preimages, a live selected
survivor and the other pair's applied and OUT/IN/Source absence. Only the
scalar fold changes in memory; the Append keeps its bucket and Original.
The writer rechecks the row preimages and refuses retirement. A journaled
bucket, another live pair or a terminal edit does not qualify.

A GraphOnly Contribution Delete can stage a floor-only edit alongside exact
applied Vertex Puts or a pending protected Add that owns an unpublished
header on a different pair. Admission proves the accepted pairs absent from
both the selected Edge and Source indexes and the applied topology. The
writer rechecks physical absence before selecting the floors, Origin and
Relay without borrowing endpoint rows or degree. A definite refusal leaves
the earlier Originals unchanged. A present bucket alongside an applied
Vertex Put does not qualify for this path.

The floor-only path also serves ordinary local and peer Contribution Deletes
beside an ordinary Append awaiting WAL repair on a different pair with a
shared endpoint. The complete owner census compares the Append's accepted
Edge pairs, not its endpoint set. Both cuts must prove the requested pair
absent; the staged writer rechecks OUT, IN and Source absence. The fresh
floor no longer uses graph-first capture. The earlier Append keeps its
Original, and a present or overlapping pair does not gain this proof.

A GraphOnly ordinary Add that creates a different Edge can use the staged
writer when a pending protected Add shares its endpoint. The plan verifies
every touching owner and borrows its incidence on the admitted cut. It keeps
the selected endpoint payload identity and deadline while staging. Refusal
rolls back the new plan; it does not transfer ownership of a second effect.
The earlier Original and a successful retry can select their own Source
and relay rows in either order.

A GraphOnly ordinary Add can also append to a different, already selected
bucket while a floor-only Contribution Delete or protected Source-only Add
shares its endpoint. The touching Original must own neither the target bucket
nor an endpoint edit or unpublished incidence. Core rechecks the selected
bucket and endpoint preimages in the staged writer. A definite refusal does
not transfer custody, and either Original can select first.

A certified namespaced GraphOnly Add to a new bucket can also revive an
elapsed connected Vertex beside a floor-only Contribution Delete on another
pair. The complete owner census must exclude edits to the new pair, endpoint
rows and unpublished incidence. When the repair-specific planners decline,
the selected-row stage owns the new Source and implicit endpoints together.
Definite refusal leaves the earlier Delete applied, the fresh graph cut
unchanged and only the peer Add's sender delivery queued. An exact retry can
publish before or after the earlier Delete selects its floor.

With an exact live pending Source on a selected bucket, a peer Add that
duplicates that identity is a staged no-row decision even if its HLC is
below the selected Edge floor. If an implicit Add cannot stage against a
cold finite endpoint, an exact singleton proof on the original Graph
revision can still select Origin and Relay without reading or writing
endpoint rows. A refused relay write leaves the peer delivery unapplied
and does not acquire a second repair owner.

On a certified namespaced GraphOnly cut, an implicit Add can also stage
an existing committed duplicate, alone or in a mixed batch, while an
unrelated Original awaits repair. The complete pending-owner census must
exclude both endpoints of every requested Edge. The selected planner
keeps the exact rejected and accepted positions together; definite
refusal rolls back the fresh stage rather than retaining another Original.

A detached GraphOnly Reset does not block staging an Add to new buckets
with absent or live selected endpoints outside the detached owner's scope.
The planner proves Vertex presence, payload identity or paired absence,
and floors on the selected cut; an omitted live endpoint also requires
settled incidence. The writer checks those Vertex preimages without
replacing live values or extending their lifetimes. A definite refusal
drops the Add projection and leaves only its sender delivery. The Reset
retains its Original and both operations can select independently.

On a certified namespaced Receipt cut with a detached Reset, an ordinary
implicit Add can stage when every target bucket is new and each endpoint is
absent or live with a matching cold descriptor. The complete pending-owner
census must exclude edits to those endpoints. The writer rechecks paired
absence or the selected Vertex header and payload identity, causal floors,
and selected incidence. New Sources and any new implicit Vertices select
with Origin and Relay; live Vertex values and deadlines are not rewritten.
A definite refusal leaves the Reset's Original unchanged, and either
operation can select first. Selected buckets, omitted live descriptors,
and elapsed endpoints do not qualify for this route.
The peer's separate retention clock write still precedes the Add stage.

While the Reset is detached, a disjoint ordinary Add that needs to promote
a selected bucket returns `Unavailable` before applying Graph. The Reset
keeps its Original; the Add owns no Graph rows, Origin advance or Relay
entry. A peer retains only its unapplied delivery and may already have
observed its clock high-water. Retry after the Reset publishes; a failed
preimage read or pin release is still a fault, not this deferral.

For Edge Put on a certified cut, Core decides each slot in request order and
prepares one final row plan per changed Edge. The writer streams committed
Sources, keeping newer survivors and the selected causal floors. The first
accepted live Put can create or revive an endpoint at that slot's expiration.
The endpoint retains its Vertex HLC and floors, and the Vertex write joins
the same Tarp selection and Search journal. GraphCache applies these plans
after Tarp selects the cut. On a certified GraphOnly cut, a definite WAL
refusal discards a fresh Put plan from the selected cut. When pending Originals
are proved disjoint from its endpoints, the same rule covers selected headers
and batches of only proved absences. A changed preimage also discards the plan,
and a failure after selection fences serving until recovery. An older peer Put
can advance Origin and Relay with no Edge writes.

On a certified namespaced Receipt cut, a fresh ordinary local or peer Put
can use that writer while an unrelated Add awaits WAL repair. Every retained
Original must be outside the batch's endpoints. An overlapping peer Put is
refused before persisting its clock high-water. A definite write refusal
leaves the prior Add's exact repair evidence and the selected Graph, Origin
and Relay unchanged; only the immutable peer Put delivery remains queued.
The repaired Add and successful Put retry can select in either order. This
does not admit shared-endpoint borrowing or detached Reset recovery for
Receipt Put.

While an Original awaits repair on a certified Receipt cut, an ordinary
peer Edge or Contribution Delete must also prove its independent preimage
scope before advancing the durable retention clock. An overlapping delivery
stays queued without changing the selected cut or the older Original.
A proved disjoint Delete can still stage and publish; ordinary HLC and
deadline validation remains in force.

A certified GraphOnly implicit Put can use the selected Vertex rows and
settled incidence outside an unrelated detached Reset. The writer rechecks
those rows and the endpoint degree on its cut. It can create a missing
endpoint without rewriting a live Vertex's value or lifetime. A definite
refusal leaves only the earlier Reset's repair owner, and either operation
can select first.

An Edge-disjoint GraphOnly Put can share endpoints with an applied protected
Add when the Original preserves those Vertex rows. A protected Put verifies
the rows without needing pending incidence. An implicit Put, including an
elapsed endpoint revival, can borrow the exact protected header owners that
qualify the endpoint as connected. Its writer rechecks the selected degree
and the original Sources without writing their headers or counting them as
selected. A definite refusal leaves the earlier Original and the selected
Graph unchanged. The earlier Original and a successful retry can select in
either order.

For an implicit Edge Put beside a retained floor-only Contribution Delete,
the same staged owner can borrow the shared endpoint. A Put on a pair
owned by that Delete does not qualify. The Delete keeps its floor and
Original, independently of the new Source and any new endpoint.

On a certified GraphOnly cut, a protected peer Put containing only explicit
causal barriers can stage when every target Edge and its Sources are absent,
even if exact applied Vertex Puts own shared endpoints. The writer changes
only Edge floors, Origin and Relay. A definite refusal leaves only the
queued peer delivery and the earlier Vertex repair owner. Either can select
first. This scope does not admit a live Put or an Edge retirement.

A fresh GraphOnly Contribution Delete can use the selected Source preimage
beside a floor-only Original or a protected Source-only Original on a
different pair, even with a shared endpoint. For a terminal Source removal,
the selected degree still includes the protected Add's existing header.
If the Add instead owns an unpublished header, the Delete may remove
Sources from a different settled, unprojected bucket only when at least
one physical Source survives. The writer rechecks that survivor and the
exact selected predecessors without editing endpoint rows or degree.
Terminal and same-pair edits cannot use this proof. The earlier Original
keeps its exact pair dependency; the new stage takes no repair ownership
on definite refusal.

The same staged floor-only path covers ordinary local and peer Contribution
Delete on a certified GraphOnly cut beside a retained protected single-bucket
terminal Edge Put on a different pair with a shared endpoint. The stage
proves its target pair absent in both cuts and rechecks the selected OUT, IN
and Source absence before publication. Its Contribution floor selects with
its Origin and Relay evidence; the detached Reset still owns its Source,
Edge floors and incidence. A definite refusal does not retain a new Original.
This does not admit a Delete of the Reset's pair or a selected bucket by
this scope, and does not change the Receipt pre-clock gate.

An eligible singleton Reset or terminal Delete of a large settled Edge
proves complete masking and exact Source coverage on its admitted pin. The
writer selects a retirement descriptor for the old incarnation and selects
any replacement Source on a new incarnation in the same transaction. The
foreground writer does bounded work. The admission proof still streams the
old bucket. Mixed survivors, multi-Edge plans and a busy retirement slot use
the existing streaming writer. The reclamation worker wakes on committed
debt and when the database reopens with pending debt.

Eligible peer Put and local or peer exact Delete can use that same writer
while an earlier Edge Add awaits WAL repair. The reset borrows its committed
predecessor and keeps the Add's original Source owner. On a certified
namespaced cut, a definite refusal discards the new point plan, leaving the
earlier Add untouched and any peer input queued but unapplied. The earlier
Original and a successful retry select their own Origin and Relay records in
either order. Already applied resets and embedded recovery still keep the
exact original evidence. Qualified dirty Edge Prefix Delete uses the same
row writer when the ordered victim window and the entire victim bucket are
proved.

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

The certified GraphOnly receiver gives the data runtime a one-use cursor over
its sealed spool, not a writable graph. Replication owns the wire checks,
scratch and tail; the Executor owns hidden selection or checked live replay.
An ineligible image or a decline before hidden replay can pass the same spool
to the live attempt. That attempt owns Graph effects, Search recovery, Origin
watermarks and verified finish together. Explicit embedded installers retain
the writable-applier compatibility path.

GraphOnly Snapshot stages its origin union by merging the incoming cutoffs
with ordered origin rows from the reserved active Tarp cut. Two fixed-size
row buffers bound its row workspace, and only actual frontier advances retain
undo state. The serving origin tracker stages those advances before selector
publication and releases them in the Log boundary callback. A refused selector
restores the tracker to its prior values. Old readers retain their original pin.
When Search is enabled, native GraphOnly and Receipt Snapshot selection
includes an empty Graph Search journal anchored to the same receiver-local
relay digest. The derived Search index can rebuild separately. Reopening the
selected cut can verify the existing journal without advancing the Graph
revision.

`PeerStatus` and healthy replication and CDC cursors read Tarp Origin rows
from a pinned publication cut. The acknowledged tip, count and proof root
bind those reads to the released relay publication. A mutation verifies the
requested Origin's membership or absence before admitting or acknowledging it.
Its WAL writer owns the same read pin and exact prior sequence and HLC through
commit. Repair rechecks the retained original preimage before reusing the
shared commit path. Native Snapshot selection seals the Origin families and
rechecks the captured base before activation.

An ambiguous WAL attempt retains its old pin when it still proves the
previously released frontier. A definite ordinary Graph WAL refusal can
use the current durable Origin cut in GraphOnly and Receipt-enabled mode
when every pending fault has its original proof. Independent Origin commits
remain visible to the recovery cursor. Recovery paths that must return the
exact frontier while storage refuses reads use an independently readable
Origin image. Namespaced serving binds that image and its bounded delta to
the last acknowledged relay tip, Origin count and proof root. Startup
verifies the retained relay terminals against ordered durable Origins with
bounded scratch. A write reserves delta space before applying Graph effects.
The existing acknowledgement releases its exact Origin change, or selects a
prepared image when installing a new generation. Image rotation streams the
acknowledged rows into owner-local scratch. Embedded memory runtimes own
their own Origin tracker.

Public reads hold the shared Snapshot-read latch and compare fresh pointer
certificates around detached captures, with three bounded attempts then the
shared committed fallback. Never replace pointer proof with numeric generation
alone. Capture graph/receipt/retired/origin/log/HLC and the WAL witness at one
committed cut; clone returned values before releasing it. Reserve Snapshot tails
at that cut and preserve bounded lifetime and failure cleanup.

GraphOnly fallback replay keeps the applied projection on selector refusal.
After a confirmed selector marker, its completion borrows the exact
writer-owned read pin. It retires the dense Vertex descriptors before building
the compact selected projection and preserves the replay's existing Edge
topology. Edge D3/D4 edits are held in unselectable scratch through refusal and
retry. The selected cut and its acknowledged floor witness replace those edits.
An interrupted projection after selection fences the runtime until recovery.

The selected GraphOnly and Receipt rebuilds verify persisted Vertex D3
directly on the sealed cut. On a cut normalized at its application time,
they keep the D3 rows in storage and acknowledge the selected witness.

The namespaced GraphOnly provider can omit a permanent connected Vertex
descriptor while its primary and metadata remain in Tarp. Startup and a
selected Snapshot verify the Vertex pair and the matching topology on the
same certified cut before omitting the slot. A staged Put can release its
permanent descriptor after the durable writer and floor owners acknowledge
the result. An uncertified or normalized cut retains the affected slots.
Pending protected Add owners retain their exact Source journals until WAL
acknowledgement, so Core readers can reconcile missing endpoint descriptors
with incidence from the same pin. The clean GraphOnly mutation path reads
endpoint degree from certified topology rows. If an ordinary graph-first
write changes membership before its WAL commits, the original writer owns
that change until acknowledgement. Dirty endpoint proofs apply the pending
membership only when the borrowed view still contains its predecessor.
Contribution retirement can keep a physical header under separate custody.
An ordered GraphOnly Snapshot can replace covered Source and WAL-only Add
owners through the same sealed selected rebuild. It rechecks the prior
topology and the exact pending Source owners before the selector. A
selector refusal preserves the prior cut and those Originals.

Fresh namespaced GraphOnly startup certifies an empty topology at its initial
revision. Reopen and staged Snapshot verify the durable Edge headers,
incoming rows, endpoint degrees and totals on the same cut. On reopen, each
expiry chunk checks the prior cut and binds its exact successor before
startup publishes the final topology. A chunk that needs staged writing
reserves its row runs, engine input and candidate DATA from the same volume
budget. Configured refusal keeps completed chunks and leaves the current
chunk unapplied at its original cursor. The
GraphCache serves settled headers from that cut and tracks their occupancy
with a scalar. An accepted writer that needs a temporary bucket transfers
occupancy to the bucket. Acknowledgement returns a retained header to
durable-only ownership. A terminal Delete removes the occupancy once.
Cuts without the certified row indexes and detached images that lack a
sealed replay proof can use the materialized projection.

The namespaced GraphOnly provider keeps settled Edge D3 barriers and D4
deadlines in Tarp after certifying Source order and the Edge floor census.
Startup owns each normalization write and certifies the resulting Graph cut
before trimming relay history. Scoped writes and expiry verify the original
floor and acknowledge the resulting witness. GraphOnly replay keeps changed
floors in private scratch. A sealed, normalized native Snapshot can retain
D3 on disk when its selected Graph and floor witness agree. This includes
ordered snapshots that supersede an exact accepted Add with elapsed Sources.
Unqualified detached images use the materialized compatibility projection.
An equivalent repair check streams the ordered Sources for settled buckets.
A sealed live replay containing only Edge D3 and D4 can use an entirely
durable-only base. Its checked admission owns that base; replay does not
open a separate Vertex pin. It keeps the attempt-owned base pin through
refusal, streams untouched headers into the replacement and checks changed
Source bytes against their accepted owner before selecting it. Checked
mutable replay that includes Vertex effects still uses its typed Vertex pin
when the backend supplies one.

An exact pending Vertex absence is applied before a bounded Edge prefix scan
selects its candidates. The original prefix Delete owns its accepted Edge keys
and floor changes through WAL repair. Where a pending mutation prevents proving
the ordered candidates, the handler returns a retryable error before applying
the Delete.

Native Receipt baseline validation streams Graph, Receipt and Origin records
from the certified evidence. Graph frames include retained Edge floors and
barriers from expired Put rows. The canonical digest uses fixed-size receipt
encoding fragments and keeps exact Original bytes and resource order.

The namespaced Receipt provider certifies the selected Edge topology and Vertex
attachment headers. Fresh initialization records the first Receipt clock with
the empty ledger and Relay genesis. Reopen certifies the selected cut before
persisting any required clock advance. Native startup validates a pinned Relay
suffix one retained reference at a time. Snapshot selection carries its
normalized Graph proof into the new generation and transfers the managed slot
to the predecessor until old read pins and retirement owners drain.

Native anti-entropy can reserve a finite tail before installation. Its token
binds the admitted peer and the responder's local position at the Snapshot.
On claim the responder compares the committed relay tip with the acknowledged
Tarp witness. It sends every local position through that declared tip and
finishes with explicit completion on the same private stream. The receiver
checks the range length and the committed Origin of each applied mutation.
Both reserved tail modes start from the same responder’s exact local cut
and omit the Origin vector. Their delivery queue reserves bytes until the
send completes, including when a reserved mutation has left the relay ring.
An ordinary reconnect uses the portable Origin cursor across responders.

A signed native Snapshot sends the frontier in ordered chunks from the same
certified read view as its Graph rows. GraphOnly sends sequence watermarks.
Receipt also carries the authoritative HLC for each Origin. The receiver
checks order, count and digest before accepting the body. It lends the sealed
scratch rows to the hidden generation writer and retains only the advance
evidence needed by already-admitted pending mutations. Receipt archive
normalization preserves the checked archive representation.

An ordinary native private subscription queues positions in the committed
relay. A full delivery opens the exact retained cut, reads one mutation and
releases its pin before sending. Identity delivery projects the same committed
position without loading the value. Eviction between queuing and delivery
ends the stream with a retryable error. The next cursor admission decides
whether the peer needs a Snapshot.

The ordinary signed Subscribe handler admits four streams per certified
member within the cohort limit. These slots cover request decoding, an idle
live follower and a same-responder Snapshot tail through handler exit.
The request frame is limited to 16 KiB or the configured smaller read limit.

The signed GraphOnly and Receipt peer planes require finite message limits
that support counted Resume and advertise it on authenticated `PeerStatus`. Pump and
anti-entropy send an ordered, sealed Origin upload over the admitted HTTP/2
stream. The responder separately accounts for upload decoding, member-owned
scratch, live stream slots, the retained-history proof and delivered response
bytes. Each certified member can hold two streams within the cohort limit.
The responder proves continuity against a committed cut before emitting
mutations in relay order.
When the donor proof spills, it reserves the sort-run payload from the exact
retained window and file allowance on the Graph filesystem. It releases that
charge when the proof closes. Volume refusal returns `ResourceExhausted` so
the peer can retry the same committed cursor.
At the end of the captured relay suffix, the full upload is released. Live
delivery keeps only positions ahead of the same donor: one inline or several
in a sealed sparse spool. The sparse spool is admitted against both the
signed scratch pool and the same Graph volume while the original upload
still exists. It stays bound to the admitted request; its charge and the
stream slot are released on handler exit.
Temporary resource pressure leaves the committed positions available for a
retry. Proven missing history enters the existing Snapshot recovery workflow.

Pump and anti-entropy query a single Origin on the committed cut. An unscoped
durable `PeerStatus` returns the complete vector through 128 Origins. Above
that limit it requires a point query before visiting rows. Ordinary portable
resume captures hold at most 128 durable Origin rows and require counted
Resume for a larger verified frontier. Anti-entropy discards local Snapshot
resume positions for peers that have left discovery.
Signed PeerStatus requests use two concurrent slots per member within the
cohort limit. The owner acquires its slot before decoding and releases it
when the HTTP handler exits. The decoded request is limited to 1 KiB or the
configured smaller read limit. The transport also bounds the unread body.

The [signed caller](../server/replication/peer_transport.go) independently
limits each unary response to `B = max(16 KiB, local certified mutation frame
limit)` before protobuf decoding. The inline floor covers the 128-row
diagnostic vector (at most 68 encoded bytes per row) plus status metadata.
Older responders may ignore point scope and return a full vector within `B`;
larger vectors require a point-capable peer or a sufficient local limit.
Nonmatching legacy rows do not prove point absence. Unsigned/embedded callers
retain their existing transport behavior.

The response body allows at most `B+1` bytes through the workload read boundary,
including Connect's oversize probe, and Connect limits the decompressed
payload to `B`. Count the encoded and (for gzip) decompressed buffers
separately, including growth slack. Even empty Origin rows require two
bytes each, so the protobuf can allocate up to `floor(B/2)` row objects,
not merely one. The decoded fields can coexist with both buffers during
decode. This is a backing limit; Connect can still discard excess
decompressed output from the already bounded compressed body. There is no
new shared credit or change to the workload's cancellation or body-close
checks. Count this workspace apart from mutation and Snapshot budgets.

After decoding, the shared transport selects the requested Origin once and
returns a value containing the responder ID, the scoped sequence and decision
flags, two status strings, the Snapshot format, and Resume capability values.
Neither the protobuf nor its Origin slice, rows, or unknown fields survive in
the observation. A Pump Snapshot and same-responder tail retain only this
observation from the probe; the decode backing is not a follow-up owner.

An ordinary peer mutation received ahead of its predecessor charges the
encoded frame and a separate 32 MiB shared logical allowance for retained
protobuf structure before cloning. Promotion to the frontier keeps that
charge until publication or discard, including Original repair. A contiguous
mutation uses a separate 32 MiB structure allowance and one extra slot for a
wire-admitted frontier when its normal allowance is full. A predecessor can
enter even when the future buffer is full. The structure allowance remains
with an Original through repair.

An admitted private Snapshot request holds the runtime export credit before
decoding the request and through transport cleanup. Direct Snapshot callers
use the same credit pool. Stored `BackupSnapshot` uses that runtime pool as
well. Its HTTP owner retains the credit through the final writer and read-pin
release. The HTTP owner interrupts a blocked Snapshot request body at its
admitted deadline or when its admitted authority ends. GraphStore observes
open read pins across generation selection, including count and oldest age.

GraphStore retires old generations in resumable chunks, releasing the marker
iterator before a writer turn. Ordinary oversized updates share up to 25 open
scratch run files per GraphStore handle across the primary, topology and floor
sorts. GraphStore reports current and peak open files and encoded bytes.
Tarp owns the separate physical replacement DATA and its retirement.

Edge D3 export streams the ordered rows from the acknowledged cut. A bound
generation export overlays only the original pending edits, each checked
against its durable predecessor.

Settled GraphOnly expiry checks Edge headers, Source identities and incoming
membership on the writer cut. It applies the verified terminal Edge and
endpoint changes after the physical commit. The bounded proof also covers
elapsed Sources awaiting reclamation in an acknowledged C2-retired bucket.
A definitely refused structural write leaves its candidate due. The next
maintenance tick resumes from the last safe discovery position at the
original cutoff, keeping the effects and counts of already committed
chunks. The writer rechecks the candidate's topology and Sources before
selection; a clock rollback or generation change invalidates the scan cut.

Ordinary expiry discovery admits encoded row keys and values before retaining
them in the page. The indexed tombstone scan also admits the projected
and reconstructed primary keys together; the primary still proves the exact
deadline. Source discovery shares its 128-item, 1 MiB page between primary
rows and checked retirement scopes. It admits the descriptor key, record and
range bounds before using the descriptor. Before checking that
the current Edge no longer selects those Sources, it also reserves the derived
Edge key and scoped header. A verified skip resumes at the inclusive end of the
detached range without visiting its Sources; a resumed primary key still
checks the preceding scope. The first progress item may exceed the byte limit,
including the bounded descriptor lookahead needed to locate it.
Ordinary Edge discovery also charges the selected Source prefix and its bounds
to the page. It proves presence in the index without rebuilding a Source key or
rereading the Edge header. The writer repeats the presence check using its
matched header on the writer cut. A deferred item does not move the cursor.
Online expiry rotates by page among the remaining Vertex, Source and D4
families at one cutoff. Between pages it keeps one resume position per family and
does not wait for the large primary scans to finish before reclaiming due
D4. Empty-Edge discovery still follows both Vertex and Source scans. A
refused writer retains the original round and candidate position; generation
change or clock rollback restarts discovery. Startup keeps its sequential
scan order. The same monotonic turn target gates ordinary and indexed
discovery inside each page, before admitting the next key or DATA read.
An entered page permits one progress item even after the target; the
target does not interrupt a read in progress or a checked writer.
These charges do not cover cursor and key-decoding workspace, topology probes,
writer preparation, or Tarp's internal read workspace.

For queued peer Receipt delivery, the typed envelope owns the original intent
and the queue keeps its admitted HLC. A definite WAL rejection can retain the
receiver's original publication evidence through retry. Ordinary Graph
publication preflight borrows one candidate for both the WAL and peer frame
checks. The actual accepted effects come from the Graph application.

Fresh public Search that waits on an active Snapshot borrows the same Query
engine slot it uses for execution. The wait releases its slot on cancellation,
refusal, or invalidation by the Search policy. Disk Search certifies its Graph
and derived index pins under the shared publication gate. It ranks once and
detaches full Vertices while holding the Snapshot-read latch. It releases the
disk reader before rechecking
storage and publication faults. A fault that was repaired during ranking still
refuses the result. A refresh wait releases both Graph latches before selecting
a new pair.

On the durable public path, built-in query analysis admits its normalization
and token backing before allocation. The retained tokens share the request
workspace with the verified change checkpoint and overlay. The term cache
(including misses), clause plan, dictionary rows and expansion scratch join
the same live accounting before posting cursors, authorized positions and
ranked output. Ended scratch is not counted in later quotes; the request
settles the one high-water reservation after ranking and projection.
Foreground changed-document projection, analysis and preparation reserve
their allocations against that same workspace before allocating. The
prepared position backing transfers to the overlay without a second copy;
temporary backing is released from the live quote when it is no longer
needed. Expiry and replacement overlays admit deadline, old-document and
forward inputs before decoding or retaining them. Outer inputs remain charged through
nested reads, term decoding and overlay growth. A retained term key transfers
to the overlay without a second scratch charge.

Public ranking admits stored candidate DATA before using it, even for
candidates later excluded by prefix, authorization or rank. A detached
candidate key stays charged alongside live cursors, positions and rank
backing until it is dropped or transferred to the rank window. Ranking
does not retain the encoded document version.

Native public disk Search continuations reserve detached page backing
before copying hits or promoting the cursor session, for both key/score
(including the default) and full-Vertex projection. A refused reservation
leaves the same cursor position available for retry. The existing response
owner holds the detached backing together with encoding credit through
handler return: the public Data reservation in OFF and `CurrentOutput` in
OIDC. Fresh queries keep their existing ranking and projection budgets.
Paging acquires no additional Graph or Search index pin, and the policy and
authority checks still apply to the outgoing page.

Native status inspects the committed Search cut with a bounded workspace
in both OFF and OIDC. It releases that work with `Finish(0)` before encoding
the fixed-shape counters. A work refusal reports an incomplete view without
invalidating the selected base. Serialized metrics inspections use the
same bounded validation without a response reservation.

Write-side capacity validation accounts for current Graph postimages,
derived overlay and preparation, proposed decoded fields, and already
held encoded proposal backing together. Both input streams can have one
postimage live while the overlay is checked. The proposal backing stays
charged even after a stream ends. The local ceiling adds source allowances
and retained proposal bytes to the derived maintenance ceiling; an external
reservation quotes live work, not that full ceiling. The Graph journal
has its own retained limit and integrity proof. Graph-owned certification
and Graph staging outside the captured proposal are separate, as are
Tarp engine and physical capacity. The [stored Vertex decode allowance](#stored-vertex-decode-workspace)
covers temporary backing not included in the live quote.

The Graph input admits encoded key work, verified postimage DATA and
overlapping retained decoded Vertex fields before projection. Foreground
reads share the request quote with the verified change checkpoint. The
journal verifies its entire bounded suffix even when the borrower refuses
workspace; a later integrity error takes precedence over that refusal.
Advance and rebuild can share an explicit quote with derived work. Their
default limits bound native input separately from the existing derived
ceiling, so legal Graph values need not fit the searchable document limit.

Search control reads use bounded engine scratch outside the live query or
proposal quote. Before decoding or retaining values, they bound footers to 16 KiB, selectors to 8 KiB,
the LNS2 source cut to its exact encoded width, allocator counters and
retired floors to eight bytes, and base markers to the supported empty or
one-byte widths. The existing format and seal comparisons still apply
within those widths. Lazy startup borrows the existing Graph row allowance
to check at most the first verified document. A retained expired row is
not an empty cut, and a legal wide Binary row can defer startup without
reserving a sidecar base.

GraphStore checks the fixed widths of the LGS7 manifest, Vertex expiry
watermark and each D4 deadline completion marker and revision before using
them. The selected generation marker must be empty, and the managed
Snapshot scan admits only empty or one-byte marker values before checking
their contents and identity. GraphStore also checks the empty incoming-Edge
and Source-order markers and exact incoming pair rows, and the 16-byte
topology totals and degrees.
Topology verification matches ordered degree keys before reading their
values directly from DATA. Causal point and deadline preimage reads check
the fixed D3/D4 payload width, empty deadline companions and the 24-byte
Edge floor census. Ordered deadline verification and minimum scans read
admitted DATA on the pinned cut. Only replay scratch floor rows can use an
empty deletion mask; a projected deadline always needs its full primary.
Ordered Edge causal and barrier walks and the hidden Source census use the
same physical verification and shape checks. Source scope and writer census probes
admit the supported logical or scoped Edge header; certified scoped
selection still requires the scoped header. Exact Source absence probes
require the canonical primary width and empty order row rather than treating
wrong widths as absence. Width-valid rows still need the same content proof. These bounds
do not cover aggregate Graph key reconstruction or maintenance work,
generic Snapshot and Backup scans, or Tarp's verification during open.

Full disk base builds bound document projection and analysis together
with the queued derived write batch. Variable row keys and encoded values
are admitted before allocation, including their overlap with that batch.
The default rebuild ceiling allows one maximum-width escaped output key
independently of the searchable text limit; the advance ceiling is unchanged.
Sorted posting input, term decoding and the growing block share the build
budget with queued Deletes and Puts. After flushing the batch, final
verification admits each key and DATA value before use and checks the
row count and digest. Footer encoding is bounded separately on that same
workspace, which must settle before the candidate is sealed. On cold open,
footer and corpus-statistics widths are checked before decoding them.
Incremental advance uses the same maintenance ceiling for live document
preparation, the TTL overlay, the rewrite plan and queued writes. New posting
runs borrow the overlay. Tail growth admits both posting arrays while they
overlap, and packed positions, rewritten blocks and new forward rows reserve
their encoded buffers before allocation. Ordered predecessor and forward
scans admit reconstructed keys and verified DATA before retaining the values.
The plan takes ownership of the encoded forward value without copying it.
Advance admits the initial seal before it consumes the Graph suffix. The
same budget covers derived document and term reads, the first-deadline scan,
and existing-row probes as the ordered write batch grows. Advance drops the
overlay and plan before reserving footer encoding alongside the staged
writes. A refusal keeps the current footer and selector and leaves the
accepted Graph suffix available for retry. This Search scope excludes
Graph certification and writer preparation, Tarp internals, and overlapping
physical generations. Decoder scratch has the separate allowance below.

A Search selection retry checks the Graph lineage and previous selector on
the writer's Snapshot. Both checks share the cut that can install the next
selector reference. Refresh proves whether the pending base is still selected
on a pinned Graph cut. It adopts a proven selection on that cut. If the cut
proves the base is unselected, refresh releases its Graph pin before retiring
the obsolete sidecar base and captures the current Graph cut before resuming.
An interrupted retirement keeps the pending ID for retry. Retirement replaces
per-base reservation markers with one durable allocation floor, atomically
with removing the finished markers.
Startup processes at most 64 marker-only bases per turn, preserving selected
and pending bases. After withdrawing a base's footer, the exclusive writer
collects one sized key-only delete batch at a time. It closes the iterator
and its Snapshot before applying the batch, then seeks to the remaining
rows. The marker stays discoverable until all rows are gone. The cleanup
does not defer reuse of B+tree pages across batches with its own scan pin;
independent readers keep their old roots. This does not bound old physical
Tarp DATA/INDEX or guarantee a reduction in filesystem allocation.

Query emits one bounded terminal Search observation. The serving provider
records it in Prometheus and on the original request trace.

Publication observers run after gate release and cannot re-enter the owner.
Scrapes read atomic waiter counters without acquiring the publication gate.
Capture callbacks cannot re-enter the owner or retain mutable state. Preserve
existing callback ordering and resource shutdown joins.

### Stored Vertex decode workspace

The [storage codec](../server/internal/graphstorage/vertex.go) decodes one
presence-tagged payload of `n <= R`, where `R = 33 MiB` is the Graph record
envelope. The implicit-nil tag needs no Protobuf decode. The explicit tag
uses the eager decoder for [Vertex](../proto/graph/v1/graph.proto) and its
Timestamp and Duration children. It has no repeated fields, maps, or
recursive known messages. A duplicate key or oneof field may overlap its
replacement, and repeated singular messages merge into the current child.
Each live field copy draws from distinct wire bytes, including an old
oneof and its candidate. Unknown fields append a tag no wider than the
input tag and copy the field bytes; `protowire` scans unknown groups with
bounded recursion, not a separate object tree. This also bounds the
decoded prefix of an input rejected later.

On the pinned Go toolchain, byte-slice growth and size-class rounding
need at most `2l + 64` bytes for each live backing of logical length `l`.
An append grows directly to the requested length, doubles a capacity
below 256, or takes `1.25*capacity + 192` steps from a capacity below
the requested length. The small size classes fit the 64-byte slack;
above 32 KiB, 8 KiB page rounding fits within `2l`.
There is at most one extra old array during a growing append: its
capacity is less than the new length, which is at most `n`. The existing
`vertexPositionBytes` shell covers the fixed messages, oneof wrappers,
projection/version, and small rounding slack. Thus the decoded variable
backing is bounded by `3n` at peak with that shell, of which `2n` is
already charged by `searchVertexWorkspace`. Add only `n` during the
synchronous codec call, never across a yield. This is live application
backing, not cumulative allocations, Go stack or allocator retention,
or a heap/RSS measurement. The raw DATA backing is separately charged.

In [rebuild](../server/internal/dataruntime/tarp_search_disk.go), the ordered
scan can keep the raw row, paired keys and previous logical key across
the yield; the projection and the derived builder's existing work also
stay charged. A changed-document read instead drops its raw DATA quote
before yielding, leaving the projected Vertex and version alongside
the verified suffix keys. In [write admission](../server/internal/dataruntime/tarp_search_admission.go),
the captured proposal caps the sum of encoded postimage lengths at
32 MiB and charges actual retained slice capacities and keys. Decoding
borrows that proposal's input. The current and proposed streams can
retain a projection each, but `mergeDiskPostimages` resumes one producer
at a time and clears its old projection slot before pulling the next
row. Add the decoder allowance once, to the active stream, not to both
paused projections or to both preparations of the writer cut.

For one certified namespaced GraphOnly or Receipt runtime, add the
following to the existing workspace totals, not to request quotes:

- **Public Search and status:** the OFF Data pool and OIDC `CurrentOutput`
  each already reserve at least `3n` during a changed-document decode
  (`cap(raw) + 2n`). Both routes share their mode's 2 GiB pool across
  browser and API. OFF therefore needs at most one third of that pool
  as additional decoder backing. OIDC also caps all admitted requests
  at eight, so its smaller additional bound is `8R`. The fresh Search
  engine gate does not cover status.
- **Other Search owners:** add `3R` for at most one serialized metrics
  inspection, one refresh worker and one local writer validation.
  Inline startup precedes serving and does not add another worker.
  Advance takes the writer admission slot and excludes Search readers
  during decode. Rebuild decodes before taking that slot, so budget it
  alongside already admitted readers and writer work.

Public native [Vertex point and scan](../server/internal/dataruntime/vertex_materialization.go)
and [traversal](../server/internal/dataruntime/illuminate_materialization.go)
already charge an `8n` fetch factor for raw input and transient backing.
Do not add the Search allowance to those reads or to Search's final full-Vertex
projection, which uses the same fetch allowance. Old pins, Graph staging
and other storage consumers retain their own lifetimes. No new admission
condition applies to a legal wide stored value or an accepted Original.

## Public graph read contract

Vertex Get, value and key Scan, Count, Edge Get and Scan, Degree and Illuminate
use [graphread](../server/internal/application/graphread/). The caller lends an
admitted view for each attempt. The application returns detached results and
continuation positions from the successful attempt. Vertex prefix Delete dry
run shares the Count path. Edge prefix Delete dry run counts authorized
live Edges from the ordered durable read view. Each applies its victim limit.

Durable `GetEdge` and `GetEdges` borrow the public read workspace from OFF
and OIDC. They admit the batch plan and one ordered fold's probe and seek
backing before opening a view, and keep that credit across read attempts.
After the final attempt releases its view, the fold allowance returns to
the same request pool. The response borrows its key strings from the
request and keeps only the positional shell allowance through namespace
mapping and encoding. A failed read retains no output credit.

Both OFF and OIDC also lend the existing public read workspace to prefix counts.
Vertex counts admit each encoded key before use, including keys
whose metadata proves they have expired. They never fetch value attachments.
Edge dry runs reuse the ordered Edge page's Tail/Head and Source-fold
allowances, including the fixed Tail/Head allowance under a scoped view so
excluded pair widths do not affect admission. Counts reuse work credit
across rows and certified attempts without retaining keys. The cut closes
and all read credit returns before the transport encodes the scalar result.
Only the dry-run branches of prefix Delete use this read workspace.

Durable `WatchChanges` VALUE projections use the existing response workspace
lent by OFF and OIDC. For Edge images, scope and committed-cut checks precede
admission of the pair's ordered probe and seek backing. Each endpoint, header
or canonical Source read reuses one row's allowance alongside that backing and
the pending visible frame. An intermediate send can still hold the next image,
so the projection's high-water returns to the request pool only after the
mutation's entire projection and synchronous sends unwind, also on failure.
Input, ticket, queue, cursor and transport encoding credit keep their original
owners and lifetimes. IDENTITY does not read the image. A projection refusal
does not publish an advanced cursor; a settlement failure terminates the
stream without masking an earlier projection or send error or revoking a
cursor already sent.

The durable Degree and Illuminate adapters borrow the existing response
workspace on both OFF and OIDC for ordered reads and for their live rank,
graph or solver state.
On the selected cut, they admit seek backing and each encoded key before
reconstruction. A suspended range carries one encoded and decoded row;
Degree's candidate can overlap an inner adjacency scan. A key retained by
the rank, graph or streamed solver transfers its charge without a copy.
The certified Source fold admits its pair-derived seeks before construction
and reuses the allowance for one endpoint, header or Source row at a time.
Cumulative row and byte limits remain independent. Scoped adjacency uses
a fixed key-decode allowance before pair filtering. If retained work grows
beyond what that allowance covered, the scan renews it after releasing the
current row and before advancing, even if there is no next key. A denied
pair's width cannot change the quote, and denied pairs are never folded.
The workspace keeps its high-water across certified attempts and through
response assembly. Illuminate still reserves reduction scratch for the
detached result after releasing the cut. After assembly the unused credit
returns to the same request pool. Degree keeps its final rank and shell quote;
Illuminate keeps its conservative detached graph, decoded values, reduction
result and shell quote for namespace mapping and encoding. A failure
before handoff returns the workspace without retaining output credit.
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
