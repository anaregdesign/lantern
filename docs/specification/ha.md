# High availability

## Topology and acknowledged durability

Every node owns a persistent Tarp database, a stable NodeID and the sole writer
for its local Origin. Each replica must have a private HTTPS origin that
approved peers can reach directly. Every node owns its Graph generation,
Relay, Origin publication, HLC and optional Receipt ledger. Do not share a
writable database, clone an active NodeID, or use a load-balanced alias for a
private origin. DNS resolves signed origins. It grants no membership. A
StatefulSet with per-node volumes, explicit Compose or Nomad identities, or
stable VM endpoints can provide this topology. Address-hidden and recycled
instances can run standalone with a persistent volume.

Public success acknowledges one locally certified commit. Data delivery is
asynchronous. A second node may still report the prior state after client
failover. Cross-replica read-your-write, linearizable Graph reads, synchronous
multi-node durability and cross-partition exactly-once execution require
stronger coordination. The qualified topology is a single site within the
configured time and network assumptions. Read and Search use the answering
node's cut. A continuation keeps its originating scope and process.

## Workload membership and authority

Private peer traffic requires a current signed workload manifest and mutual
TLS at the exact approved origin. The signed workload record binds member ID,
workload URI and key to that HTTPS origin. Match mode, domain, generation and
namespace. The Graph NodeID and its Origin frontier are separate state carried
by the authenticated transport. Keep a durable revision
floor. Refuse older and conflicting equal revisions, mismatched identities,
and windows that exclude any end of the trusted-time interval. A malformed
successor grants no access. Public credentials and Roles cannot admit a
private peer. Their contract is in [Authentication and authorization](security.md).

Keep the incarnation of a member only across uninterrupted, unchanged roster
membership. Removal withdraws admission and invalidates streams and
reservations for that incarnation. Re-adding identical credentials creates a
new incarnation. A new signed data cohort retires the preceding cohort's
admissions across both observed and missed membership changes. Check admission
at protected receive, apply and send
boundaries. Keep the old handler's charge until it drains. A renewed unchanged
member can start a new admission. An admitted operation keeps its original
expiry and elapsed-time cap.

OIDC pairs the data membership with native authority. Control uses the fixed
original cohort of 1–31 voters and a strict majority of distinct votes. Its
durable promises and accepted values, exact signed ballots, highest prior
acceptance and applied/drained proof protect policy selection and renewal.
Observed data peers cannot shrink that cohort or certify policy. A three-voter
cohort requires two qualified voters. An authority or time lease that cannot
be renewed ends protected processing at its finite admission boundaries.
Admitted peers can still deliver application effects.

## Routing and partition behavior

Readiness requires a verified/open serving cut, applicable workload and
security readiness and no drain. Replicated routing also requires completed
bootstrap, no observed lag above the configured threshold and compatible
Search configuration. Bootstrap checks the receiver's committed cursor and
local Origin against the peer's proof. Then it requires positive admission
of that cursor by the authenticated donor. A verified Snapshot requires
admission of its bound handoff. Empty discovery cannot turn a replicated deployment into
a standalone one. Readiness controls routing. RPCs still check their own
admission and output authority. Diagnostic Health follows its public exceptions.

During a data partition, a node with local storage and all applicable
admission can accept local operations without a data quorum. Lag or missing
Search agreement can withdraw it from routing. OFF also withdraws workload
admission on membership expiry. OIDC additionally needs current time and
policy evidence. Control decisions and authority renewal need a current
quorum. Already admitted work remains subject to its original validity
boundaries. Opening, uncertain selection, verified repair and drain retain
their local fencing rules.

Replicas applying the same certified effects select the same total-HLC Put or
Delete decision while the applicable causal floors are retained. Add-only
Sources join by exact identity. An Edge Reset keeps only later Sources.
Targeted contribution Delete keeps a per-ID D4 floor. At a common observation
time, folding the surviving Sources in canonical (HLC, ContribID) order
preserves the same binary32 result. A D4 floor must reach the relevant replica
during its retention interval and still govern subsequent stale deliveries.
If a receiver accepts unproved old history
after a floor expires, that history can resurrect an identity. Require
verified coverage before accepting historical work. When that proof is
unavailable, quiesce the affected history and reconcile against a verified
authoritative cut before reopening the historical admission. Zero lag and
equal counts cannot substitute for causal evidence.

## Peer synchronization and resource ownership

Pump and anti-entropy share the certified executor and private transport.
Scoped status returns at most the requested Origin witness and the Search
fingerprint through the authenticated responder connection. Compare a verified donor frontier
against the receiver's committed Origin. Replay a contiguous retained suffix,
or use a verified Snapshot for a proved gap. EOF, timeout, canceled membership
and successful enqueue do not establish catch-up. Re-read the committed local
frontier and retain residual lag. A committed frontier alone cannot verify
the bytes of a duplicate. Require retained exact Original evidence or a
covered certified cutoff that keeps older frames out of Apply. Reject
differing evidence for the same identity. At a fixed frontier, each verified next
commit reduces the remaining distance. Reachability, retained history,
storage headroom and fair progress are operational premises.

Each selected native Relay generation indexes a retained Original by Origin
and sequence. The forward and reverse indexes share the publication and
retirement of the entry and consume its storage budget. Reopen checks both
indexes against the retained suffix. Duplicate delivery uses one selected cut
to verify the exact entry, digest and Original under a bounded read charge.
An index from another generation, a missing Original or a failed read gives
no acknowledgment. A conflicting Original fails closed.

Pin the Snapshot capture with its exact responder-local tail reservation.
Validate the complete ordered image in a hidden generation and use the
[durable selection contract](durability.md). A claim binds the original
authenticated responder incarnation, private origin, capture, scope, token
and next sequence. Recheck the original admission when binding the tail
request and admit that request independently. A same-address replacement,
removed member or invalid next frame cannot continue the claim. Preserve the
selected image and earlier committed prefix if the next frame fails. Keep
slow, canceled and unclaimed state charged through actual release. Charge
retained and ahead-only Resume representations together while they overlap.

## Node recovery and destructive loss

Intact restart opens the same NodeID, epoch and selected state. Finish
mandatory repair before serving and reuse the exact Original bytes, HLC and
Graph effects. Certify the Graph, Origin, Relay, Receipts and Search against
the selected cut. For a verified log gap the peer installer uses the declared
GraphOnly or Receipt profile and its certified tail. Repair by a peer and
replacement of the last authoritative disk have different custody.

Fence the old issuer before binding its NodeID to a replacement disk.
Require independent final sequence and HLC evidence that the recovered local
Origin has not rolled back. If custody or the floor is unknown, use a fresh
Origin under explicit reconciliation. An ordinary GraphOnly point, even if
verified and usable as a data seed, cannot authorize reissuing under an
unproved former Origin. Preserving a Receipt epoch after destructive loss requires the original
NodeID, native verification and an independently retained witness of the
final quiesced cut, including all acknowledged in-horizon Originals. Quiesce
public writes and peer Apply before capturing the witness. An older scheduled
point establishes only its own cutoff. When the final cut is unknown, keep
the old epoch offline and use explicit new-epoch provisioning and
reconciliation. If continuity at the original endpoint cannot be proved,
reconcile a possibly sent ID by status only. Restore native authority and
membership through their separate custody procedures.

Every configured native data peer listener requires an existing D4-enrolled
Graph, its configured independent checkpoint and exact selected author
certificate under current workload membership. This includes a fixed
single-member OIDC cohort and applies in GraphOnly and Receipt mode. Require
an active checkpoint that binds the persisted Graph Origin and certifies the
selected history before traffic is admitted. A supplied `LANTERN_NODE_ID`
must match that persisted Origin. Peer-mode Receipt opens an existing ledger
under its immutable `restart` policy. A scheduled Backup or a serving-time
`fresh` Receipt initializer supplies no authority to create a peer cut.

For a new Origin, use `data-author enrollment` to derive the reviewed public
identity inputs from the configured signed workload roster and local workload
certificate. `data-author init` creates the empty native state and an independent
checkpoint while stopped. Select the approved genesis or successor before
starting the Server. For a same-Origin physical replacement, fence and drain
the old issuer and retain the final point's NodeID and cut SHA-256. Use
`restore-graph-store` with that independently witnessed cut and the same author
checkpoint. Keep the checkpoint outside Graph, Search and Backup storage and
retain it through restore. When the final cut is unknown, reconcile a new
Origin under the separately authorized procedure. `init-graph-store` provides a
standalone Graph with a new random Origin.

## Cross-publisher D4 coverage

Reconcile at an all-author cut before reopening unproved history. Under the
signed predecessor cohort, fence new Originals and settle already admitted
Graph and Receipt publication. Obtain each predecessor author's authenticated
final sequence and HLC, bound to its exact workload incarnation and registered
Graph Origin. Require the reconciled donor's selected Origin cut to cover
those exact final sequence and HLC pairs. A sequence-only recovery point or a
different sequence or HLC cannot establish that author's final cut. Each author
can acknowledge data independently, so a control quorum can certify authority
but cannot account for a missing author's
final writes. An unavailable predecessor blocks continuity until its exact
final cut can be proved. An explicitly authorized destructive restore enters
a new lineage and retires the previous Origin authority. A new lineage starts
from a certified empty or reconciled image.

A new, explicitly enrolled history can select epoch one on a stopped, empty
native Graph. Every enrolled participant uses the same signed roster and
certificate. The certificate binds every Graph Origin and author key in the
roster, the shared empty profile and any immutable Receipt policy. The stopped
donor signs its verified empty profile. The operator checks the complete plan
and signs that exact proposal separately. Each node rechecks its own enrolled
identity, absence of existing Graph, Origin, Relay, Receipt and retirement state,
and qualified time. Lantern computes the exact target digest with the new
certificate and roster row. It synchronizes the independent selection record
and terminal custody checkpoint before inserting the row into the native cut.
The prepared checkpoint activates only after the exact new cut and current
authority are verified. An interrupted activation resumes with the same
immutable artifact and prepared checkpoint. An already populated history follows
predecessor reconciliation.

An OFF peer or provisioned OIDC peer can explicitly supply the signed genesis
certificate and its exact signed roster at first Server start. Before acquiring
time, verify the signed inputs and the exact prepared native cut. For Receipt,
the offline operator signs the exact epoch and policy fingerprint after recording
the initial issuance and reviewed proposal in durable custody. Match that signed
pair against the configured pair and the selected native ledger. Verify live admission
with the workload time owner that serving will use. OFF opens its own owner.
OIDC starts its separately provisioned private control authority and borrows
that authority's existing workload time lease. Public and data-peer listener
adoption follow native selection and independent custody activation. An
interrupted selection can finish only with the same immutable artifact bytes.
Once active, presenting the exact same pair leaves the cut unchanged and takes
the ordinary serving startup path.

An explicit OIDC `init-security --data-author` can initialize the provisioned
control and data membership, a fresh bound Graph, its independent author
checkpoint and an empty Receipt ledger under the immutable restart policy.
The Receipt clock starts at the qualified upper UTC bound of that invocation's
control owner. The initialized author stays unenrolled until the signed
genesis is selected. The stopped donor and offline signer prepare that artifact
without acquiring another workload time owner.

Retain an exclusive author custody record outside the Graph storage and its
Backup and restore trees. It binds the deployment, workload, Graph Origin and
previous history epoch. Drain local Graph and Receipt Originals under the
publication owner, then durably freeze the exact final sequence and HLC in
the custody record before issuing its signature. Startup and every same-Origin
restore consult this record before permitting new Originals. A recovered image
under the fenced epoch keeps the fence even if the image predates it. Release
it only after verifying and selecting the successor certificate and its exact
recoverable cut. A missing or contradictory custody record requires explicit
reconciliation or a newly authorized Graph Origin before write admission.
Same-Origin restart or archive restore also checks independent evidence of
the last acknowledged local cut. Bind an enrolled Graph image to its independent
checkpoint with an immutable identifier in Lantern's GraphStore manifest. Treat
a missing or mismatched checkpoint as refusal, including when an old image
reopens successfully at the storage layer. For each new Original, bind the
intent to the exact prepared native cut, including the Origin and Relay
evidence and the applicable Receipt ledger. Write and synchronize both
terminal custody checkpoints and the intent before rechecking live authority
and submitting the native write. Ordinary writes keep the selected generation
and advance its revision once. The bounded staged path can retry the same cut
after definite refusal of the batch shape. Within the GraphStore writer gate,
verify the actual selected cut and settle custody from the prepared committed
checkpoint before acknowledgment. A definite refusal from the live attempt can
consume the prepared predecessor checkpoint. After interruption, resolve only
from the validated exact postimage. A stopped operator verifies that ledger's Relay chain,
signed Originals and Origin evidence before settling an intent or signing a
fence. A committed Tarp effect with unsettled author custody keeps publication
fenced until resolution.

An enrolled standalone Author signs the exact canonical local `CreateEdge` or
`CreateEdges` effect and its request-index-aligned outcomes as an ordinary D4
Original without a Delete deadline. The same certificate, trusted time and
custody checks apply before acknowledging it. Replicated serving and incoming
peer mutations refuse the Create effect before applying it.

A portable successor certificate binds the deployment domain, predecessor and
current history epochs, cohort, exact donor generation and revision, counted Origin
digest, canonical Snapshot digest and coverage interval. Verify the authority
signature and the donor's independent signature before selection. Hash the
canonical sequence of Snapshot records with length framing, excluding the
certificate field to avoid self-reference. The exact selected donor pin owns
the header, counted sections, body and footer used for that digest. Bind their
verified evidence to the staged generation and select it with Graph, Origin,
Relay and, for Receipt, the Store and clock. Persist the selected certificate
and exact author fences across reopen. Bound the predecessor and active lists
independently by the signed roster limit of 128. Require one final fence per
predecessor Graph Origin and one starting sequence per active author. Graph Origins beyond the cohort
remain in the ordered on-disk Origin stream. Both OFF and OIDC use the cohort
bound to the history epoch. A membership change requires a new certificate
accounting for the predecessor cohort's final writes. Sign a monotone cohort
revision and its full roster digest separately from the short lease revision
and validity window. An unchanged roster lease renewal preserves the cohort
revision. A remove and re-add advances it even when the final member set is
identical. Persist the cohort through missed lease updates and restart. Retain
the signed roster used to authorize the history epoch. At admission, also
verify that the current live lease attests the same cohort and workload.
A stopped donor exports the frozen generation and revision as one bounded,
ordered artifact. Its digest covers the exact header, counted Origin and retired
D4 sections, Graph and applicable Receipt records, and terminal footer. Preserve
canonical frame order and consume the entire artifact before trusting its digest
or Origin points. The portable header clock covers the exact Origin points and
retained and retired floors on that pin under the donor identity. The custody
checkpoint continues to bind the donor's persisted local clock. The donor and
operator bind separate signatures to that same artifact. The receiver validates the certificate and exact donor artifact before
staging, and verifies the complete local predecessor and hidden candidate on the
same physical read pin just before selection. Before switching the Graph, write
and synchronize the exact successor checkpoint in the independent custody
directory. A restarted selector verifies the retained checkpoint before it
can publish the successor. Once the exact new cut and current authority are
verified, select the prepared checkpoint by same-directory replacement and
synchronization. The staged image carries the new
certificate and roster with Graph, Origin, Relay, applicable Receipt state and
Search rebuild evidence. Normalize expiring Graph rows against one qualified
lower-bound sample. Preserve the previous local Original witness and retire
its old Relay suffix with the predecessor generation. Bound retired data by the
existing generation and pin lifecycle.

A continuing donor can publish its own selected successor's exact artifact over
the private workload listener. Publication owns one verified immutable spool
and serves one stream at a time. Peer acquisition requests the exact successor
certificate digest and authenticates the designated donor in the active signed
cohort. The stopped receiver verifies the declared length, complete bytes,
signed artifact digest and terminal EOF before selecting the native cut. At the
final selector, it rechecks the original donor response admission against the
current roster and certificate interval. Lease renewal cannot replace or extend
that response's admission. The ordinary live catch-up workflow does not initiate
this operator-approved epoch transition.

### Stopped Receipt epoch handoff

A change to the Receipt deployment epoch, with or without a policy change,
uses a stopped, enrolled `data-author` successor. A policy change also requires
a fresh Receipt epoch. Quiesce admission, resolve every pending Original against
the exact selected native cut, and durably fence every predecessor Author before
preparing the donor artifact. The reviewed handoff and all predecessor fences
bind the predecessor and successor Receipt pairs, each containing an epoch and
policy fingerprint. Each predecessor also attests its own exact frozen native
cut, Receipt pair and high-water. The donor
and operator signatures bind that handoff, the verified frozen donor cut, the
exact staged donor cut and the complete canonical artifact. The predecessor
pair is required even when all its Receipts have expired. Validate both pairs
independently of the D4 history epoch. The operator's durable issuance custody
accounts for genesis and reserves a fresh epoch for each reviewed handoff. An
abandoned reservation stays consumed. This custody survives restart and Graph
image restore.

Construct the donor Snapshot from the verified frozen Graph and Origin evidence
and a separately verified next Receipt ledger. Its active catalog is empty.
The staged donor cut uses the frozen donor Graph generation and revision. Its
independent row digest covers the ordered canonical length-framed Snapshot
records. The complete artifact commitment also covers the outer framing.
Native generation allocation and the local full row digest belong to each
installer, using its own frozen predecessor and staged successor.
At one authenticated Receipt high-water, stream the exact union of every
unexpired active and retired Original from the frozen donor and, at each
receiver, its frozen local catalog. Compute the maximum frozen high-water from
all verified fences and require the authenticated high-water to be at least that
maximum and within the qualified lower clock bound. A row is unexpired when its
original deadline is strictly greater than
that high-water. Move predecessor Originals into the
retired catalog under their original epoch and policy. Preserve operation and
group identities, position and count, contribution identity, resource, intent,
exact result bytes and deadline. The Receipt epoch and operation form the exact
identity used to coalesce matching records. Conflicting rows,
changed policy within an epoch and capacity refusal leave the predecessor
selected. Verify postings and exact catalog coverage by bounded ordered scans
and charged disk staging. Any staged, active and retired generations, spools,
and mandatory recovery space share their admitted budgets. Keep Graph, Origin,
Relay and D4 evidence subject to the existing successor checks, including the
exact local Original witness. Drop no live Receipt to fit the successor policy.

Use the stopped fence, `propose-successor`, offline `sign-successor`, and
`install-successor` operations for this handoff. Supply predecessor configuration
to verify the frozen state and persist the reviewed successor configuration for
installation and restart. Before native selection, synchronize the independent
prepared checkpoint binding the installed predecessor and hidden successor
generation, revision, row digests, authenticated handoff, and exact successor
configuration.
The installer and `resume-successor` verify that checkpoint, the unchanged
artifact identity and the configured successor Receipt pair before any selector
write. If selection has already committed, verify the exact successor cut,
configuration and current authority before settling custody. Start serving from
that settled cut with a new endpoint generation. An unresolved Original,
changed artifact, stale configuration or unverified cut leaves admission fenced.
Live gap recovery and ordinary restart require the current Receipt pair. A
retired or delayed predecessor ID has no execution authority under the successor.

### Live gap recovery within a selected D4 epoch

For a proved Relay gap, a live donor can attest to a later native cut under
the receiver's already selected history certificate. The original private
response identifies the certified signing workload and cohort. The donor pins
one certified generation and revision, reserves its responder-local tail, and
normalizes the image at the qualified lower time bound. The whole time interval
must fit the selected certificate during capture and signing. The bounded
terminal proof binds the same certificate, donor cut, normalization time,
reserved tail and digest of the canonical counted Snapshot records. The digest
covers the ordered Origin and retired D4 sections and the footer. Accept the
proof after complete framing and EOF. Recheck the original response admission
and current D4 interval immediately before selection. A gap under expired or
changed coverage requires the independently verified all-author workflow.

Stage the image and its proofs through the bounded GraphOnly or Receipt
installer. Preserve the receiver's exact local Origin sequence, Origin HLC and
last Original digest even when the donor's frontier is behind. Merge retired D4
cells from the donor, receiver and normalization by maximum. Keep the selected
certificate unchanged and bind the exact native predecessor and hidden
candidate to an independently durable selection record before publishing the
candidate. Before the native selector can run, write and synchronize the exact
custody checkpoints for both a definite refusal and a committed selection on
the independent custody filesystem. Reject if preparation fails and preserve
the currently selected cut. The authorized outcome selects its prepared
checkpoint through a same-directory replacement and synchronization. Keep
the custody checkpoint, lease and bounded companion files together across
restarts. The prepared files do not establish the outcome. A Receipt baseline
preserves the Receipt deployment epoch and the
exact retained Originals while rotating its local endpoint generation. Settle
custody to the candidate only from exact committed selector evidence. The live
owner may settle custody to the exact predecessor when its reserved selector
returns a definite storage refusal. An unhealthy storage owner keeps reads
fenced until a verified reopen. If an interrupted attempt still owns an
unsettled reservation, the predecessor image supplies no proof of definite
refusal and remains fenced. A selected candidate may be settled after restart
using its exact witnessed cut and current qualified authority.

The selected all-author certificate establishes the basis for this continuation.
The prefix certified by the live donor includes only its selected Origin
frontiers. Keep residual lag for other work and resume the verified reserved
tail on the same responder. The original response remains bounded by its
admission even if a lease renews during the attempt.

An Author joining an existing lineage starts stopped with a fresh Graph Origin,
an initialized empty native cut and its bound independent custody checkpoint
in `Unenrolled`. The reviewed plan pins the deployment domain, predecessor epoch,
predecessor certificate digest and exact historical roster digest independently of
the successor and donor artifact. Verify those bytes with the configured operator
key. Verify the successor transition, all predecessor fences, the reviewed active
roster and author bindings, and the exact donor artifact. The new Author's Member
and Graph Origin are both absent from the predecessor. The active roster binds
its configured workload key, and the donor proves the new Origin's zero sequence
and absent HLC. Its first permitted sequence is one. A continuing Author uses its
locally selected predecessor and frozen checkpoint.

First authority goes through the same exact native selection and qualified time
checks as a continuing Author. Native selection imports the reconciled history
while the new Author's local Origin stays at sequence zero. The independent
checkpoint activates the new authority only after verifying that exact selected
cut. The prepared checkpoint and hidden generation identify the only resumable
cut after interruption.

An interrupted selector with the exact predecessor still selected remains
fenced. Explicit resume compares both complete native row digests with the
prepared record and can select only the same staged generation and revision.
After native selection, startup proves the exact selected candidate and its
certificate before a fresh qualified interval can settle custody. A third cut
or expired authority leaves custody fenced. Ordinary service starts from the
new verified runtime after the stopped recovery has resolved.

The lease and the D4 interval have independent deadlines. Authorize the start
of a D4 interval within the exact signed lease named by the certificate. A
renewed lease over the same signed cohort can admit later work while the D4
interval still holds. Use the trusted-time interval from the same lease check
to verify D4 coverage. The fixed publisher carries the cohort through ordinary
lease renewals and restarts. Explicit membership transitions advance its revision.

Admit an Original after the fence only when its authenticated author binding,
Graph Origin and epoch match the selected certificate, its sequence follows
the certified fence and the trusted time interval lies wholly inside coverage.
Authenticate each Original with the certified author key over the epoch,
certificate identity, sequence, HLC, effect, and applicable deadline. Preserve
that evidence through Receipt preparation, the durable Original, and relays.
The exact TLS response admission authenticates the transport hop. The originating
workload's signature authenticates the data mutation. Carry that admission with
the pending Original and recheck it before native publication. Preserve signed
bytes before and after receiver-local projection, restart, and both live and
retained Relay delivery. The Relay chain commits the proof bytes along with the
record. The author signs the immutable Original digest independent of the
receiver's projection. Retain the existing exact Original and contiguous-sequence
checks. Require
post-fence Deletes to carry an absolute D4 deadline at or beyond the end of
coverage. The deadline remains unelapsed while an Original under the same
interval is admissible. Renew at a verified
all-author cut or quiesce affected admission when proof expires. An older
Original needs established disposition or verified reconciliation before
replay. Snapshot transport authentication or an HLC age estimate alone gives
no permission to reopen history.

Carry local retirement through Snapshot normalization with a bounded, ordered
D4 section on the exact donor cut. Include retirements already recorded and
timed floors omitted by donor normalization. Merge by maximum with retirement
from the selected receiver predecessor and floors omitted during application.
Verify the section's digest, count and order before durable selection. This
section preserves evidence about known Deletes. Only the all-author cut can
establish coverage of Deletes absent from the donor's history.

Both managed Snapshot profiles require a counted Origin section followed by
the retired D4 section. Each Origin row binds its sequence and its original
per-Origin HLC to the section digest. Verify the HLC's Origin and its upper
bound against the Snapshot header. GraphOnly may carry a zero HLC for a
sequence-only recovery point. Receipt requires an exact HLC. The header
clock governs the recovered replica clock. It supplies no per-author HLC.
A descriptor also binds an empty retirement section.
The receiver verifies fixed-width cells in strict family and bucket order
and stages them with the hidden generation. Generation selection publishes
Graph and the merged retirement cells together. Incomplete or damaged
sections preserve the predecessor and its retirement evidence.

## Implementation and qualification

| Owner | Implementation direction and evidence |
| --- | --- |
| Workload transport | Keep signed enrollment, expected private origin, exact admitted incarnation and finite request/response validity in [peerauth](../../server/internal/peerauth). Exercise renewal, rollback, revocation and same-origin rejoin over real mTLS. |
| Composition and readiness | Bind the actual executor, required durable Graph projection, installed Search, Pump, anti-entropy and readiness through [providers](../../server/provider). Withhold startup certification if that Graph projection is unavailable. A certified writer always requires the staged publication path, including during recovery. Verify routing and direct RPC admission independently during lag, drain, time/quorum loss and recovery. |
| Synchronization | Keep live and finite recovery in [replication](../../server/replication). Verify partition, responder departure and replacement during tail claim, partial replay and lag, and the legal next frame under pressure. |
| Durable recovery | Keep HLC, Origin, Receipt and generation selection in [dataruntime](../../server/internal/dataruntime) and the authorized [Backup owner](../../server/backup). Verify intact restart, destructive loss, pinned predecessor and physical capacity recovery in a fresh process. |

The existing local commit, signed membership and native control primitives
support this architecture with finite configured windows. HA Edge Create
requires distributed absence arbitration and remains refused. A local
acknowledgment cannot preserve a write after all copies are destroyed or
establish cross-replica linearizability. For D4 recovery, persist a durable
coverage witness tied to the selected generation, revision, Origin range
and retention deadline, or require explicit
verified reconciliation. Classify unknown coverage before accepting a
historical frame. Carry the chosen verdict through the publication owner
and re-establish it on restart. The current retained-suffix gap check alone
does not establish causal coverage after D4 retirement. Historical
retransmission also needs an ordered Original evidence lookup within the
accepted window and an explicit cutoff for unverifiable older history.
Local physical expiry records the greatest exact retired HLC in each of a
fixed set of cells for Vertex, Edge and contribution D4 identities. The
expiry transaction publishes the cell and removal together. Reopening or
selecting a local graph generation preserves the cells. On new native peer
Apply, the selected Origin pin supplies the retired cell and the timed
primary row for each affected identity. Ordered effects that an elapsed
floor may suppress require reconciliation. The same rule applies to Adds
whose contribution ID may intersect a retired per-ID floor, irrespective
of the Add's HLC. Collisions can conservatively require reconciliation.
Check the elapsed primary again after reversible Graph preparation. A refusal
leaves the Original unapplied and does not authorize Snapshot fallback.

This local check covers retirements performed by the expiry owner. A miss
establishes only the local result. The current Snapshot uses workload TLS
under the operator-signed membership manifest, counted Origin and retirement
digests, and receiver-local canonical spool checksums. The portable signed
certificate codec verifies the signed predecessor and active rosters,
individual fences, donor and operator signatures, and exact Origin points.
The independent author custody checkpoint verifies the exact local Original
intent, durable freeze and successor cut. Enrolled startup and same-Origin
physical restore check the checkpoint against the image. Enrolled local writes
reserve an intent and settle it from the selected native cut. The stopped-node
commands select signed empty genesis or a verified nonempty successor for
continuing and newly enrolled authors. Ordinary peer Apply and Relay retain the exact
Original proof while the current cohort lease and coverage interval admit
publication. The stopped successor installer uses the same bounded GraphOnly
and Receipt collectors. It verifies the exact donor artifact and every
predecessor fence before hidden selection and uses the preserved native digest
to settle interrupted custody. Qualify automated signed peer recovery with
the same native authority and lifecycle checks on the exact candidate.

Qualify the stopped Receipt handoff through an enrolled deployment with real
predecessor operations. Exercise retained and expired Originals, changed
policy and unchanged policy under a fresh epoch, and restart under stale and
matching configurations. Verify exact receipt status under current authority,
rejection of old-ID execution, and the successor's normal Receipt operations.
Measure fixed-budget growth with a long retired catalog through staging,
selection, cold reopen and reclaim. Interrupt before and after native selection
and exercise physical capacity refusal with the independent checkpoint and
exact graph and Receipt evidence intact.

Real three-node OFF and OIDC evidence
must cover GraphOnly and Receipt applicability on the exact candidate. Record
actual authority/clock provenance and exercise faults in the supported
topology. The Lean model assumes certified storage reads, authentic signed
messages and bounded trusted time. Actual storage ordering, delivery,
network/service performance and time accuracy require runtime evidence.

The OIDC configured-source SDK4 qualification uses three native Receipt data
peers in one enrolled cohort. Each has a distinct Graph Origin, native
readiness, and the same selected D4 certificate, exact signed roster, Receipt
epoch and policy fingerprint. Retain the existing SDK4 and public control
checks through final export revocation. Collect terminal acquisition counts
from exactly three initialization owners and three serving owners of that
cohort. Accept up to twelve attempts and twelve writes across the six owners.
Controlled time evidence records its separate scope and does not qualify the
configured time source.

OIDC GraphOnly configured-source qualification uses one three-node native
cohort of the same profile. Each stopped security initialization and each
first serving App contributes one terminal acquisition record after its
owner has closed. The three Apps select the same signed D4 certificate and
roster with distinct Graph Origins. Require authenticated public Graph
replication, the private GraphOnly Snapshot format over mTLS, and a disabled
public Receipt capability. The six owners share the twelve-attempt and
twelve-write limits. This qualification covers startup and wire behavior.
The live topology fault requirements apply independently.

The OFF configured-source Receipt qualification uses the normal Server in
one three-node cohort. Collect three terminal acquisition records from the
stopped author initializations and three from serving shutdown. The same
twelve-attempt and twelve-write limits apply. Each stopped initialization
persists the qualified upper clock bound in its own Receipt ledger. The
serving cut must keep that Origin, maintain at least that high-water, and
bind the common signed genesis, roster, Receipt epoch and policy fingerprint.
Require real public Graph replication and authenticated private peers that
advertise the Receipt Snapshot format. Public Receipt capability is disabled
and exposes neither policy nor endpoint. GraphOnly OFF preparation acquires
no time and keeps the three-serving-owner proof.

## Verification

- `Lantern.HA.ready_requires_verified_graph_and_workload`, `Lantern.HA.healthy_replication_cannot_replace_oidc_authority`, `Lantern.HA.routing_refuses_excess_lag_or_search_mismatch` and `Lantern.HA.empty_peer_observations_do_not_prove_bootstrap` verify the readiness boundaries.
- `Lantern.HA.Membership.peerAdmissionBindsExactWorkload`, `Lantern.HA.Membership.renewalCannotExtendOriginalAdmission` and `Lantern.HA.Membership.rejoinedWorkloadCannotReuseAdmission` verify private identity and renewal.
- `Lantern.HA.Membership.authored_artifact_rejects_replacements_and_incomplete_bytes` and `Lantern.HA.Membership.authored_artifact_selection_retains_original_deadline` check the stopped peer selection boundary.
- `Lantern.HA.d4_live_snapshot_refuses_unproved_bytes_or_changed_authority` and `Lantern.HA.d4_live_snapshot_retains_coverage_and_response_deadlines` check the complete signed record, response and selected history interval at live selection.
- `Lantern.HA.d4_live_capture_keeps_current_epoch_delete_floor` and `Lantern.HA.d4_live_repair_requires_same_author_and_exact_persisted_cuts` check qualified normalization, preservation of local Original evidence and independent selection custody.
- `Lantern.HA.d4_live_repair_requires_both_prepared_checkpoints` requires exact prepared custody for each possible settlement before live selection.
- `Lantern.HA.Membership.strictMajoritiesIntersect`, `Lantern.HA.Membership.insufficientFixedVotersCannotAuthorize` and `Lantern.HA.Membership.laterPreparePreservesChosenValue` verify fixed-cohort authority constraints.
- `Lantern.HA.missing_evidence_cannot_authorize_snapshot`, `Lantern.HA.relay_gap_requires_snapshot`, `Lantern.HA.partial_replay_retains_lag` and `Lantern.HA.contiguous_committed_replay_decreases_distance` check recovery evidence and conditional progress.
- `Lantern.HA.foreign_or_retired_original_cannot_acknowledge` and `Lantern.HA.indexed_original_ack_requires_exact_selected_evidence` verify the selected Relay witness for acknowledging a duplicate.
- `Lantern.HA.indexed_relay_origin_has_no_gap_before_frontier` and `Lantern.HA.indexed_relay_origin_cannot_exceed_frontier` check the exact retained suffix from the ordered Original positions and primary terminal.
- `Lantern.HA.startup_admission_requires_durable_projection` and `Lantern.HA.managed_writer_always_requires_staged_publication` check startup and writer selection.
- `Lantern.HA.frontier_alone_cannot_certify_duplicate` and `Lantern.HA.different_original_at_committed_sequence_conflicts` check historical identity.
- `Lantern.HA.replacement_at_same_origin_cannot_claim_tail` and `Lantern.HA.tail_claim_requires_exact_capture_and_is_single_use` verify handoff ownership.
- `Lantern.HA.lww_replicas_select_same_original`, `Lantern.HA.mixed_history_converges_at_same_cut` and `Lantern.HA.elapsed_delete_can_allow_old_source` verify convergence and the D4 retention limit.
- `Lantern.HA.unproved_d4_coverage_cannot_admit_history`, `Lantern.HA.unselected_reconciliation_cannot_admit_history` and `Lantern.HA.elapsed_coverage_cannot_admit_history` check historical admission.
- `Lantern.HA.local_d4_retired_stamp_survives_collision` checks conservative local retirement. `Lantern.HA.missing_cross_publisher_d4_coverage_cannot_admit_history` keeps the separate selected coverage obligation. New native peer Apply regression tests exercise local expiry and genuine Receipt Originals.
- `Lantern.HA.incomplete_d4_transfer_keeps_predecessor` and `Lantern.HA.selected_d4_transfer_preserves_known_retirement` verify the retirement union at generation selection.
- `Lantern.HA.missing_predecessor_author_refuses_reconciliation` and `Lantern.HA.selected_d4_fences_have_bounded_count` verify the all-author requirement and resource bound. `Lantern.HA.admitted_d4_epoch_binds_exact_graph_origin`, `Lantern.HA.expired_or_stale_d4_epoch_refuses_original` and `Lantern.HA.accepted_d4_delete_deadline_covers_trusted_interval` verify the selected epoch's admission and retention bounds. `Lantern.HA.reconciled_d4_replay_keeps_predecessor_and_current_origin` composes the selected certificate with Original admission.
- `Lantern.HA.sequence_only_cut_cannot_cover_d4_fence` refuses a positive-sequence author fence when the donor has no exact Origin HLC.
- `Lantern.HA.restoring_graph_image_preserves_d4_author_fence` and `Lantern.HA.reopening_d4_author_requires_selected_successor` check the independent custody and successor cut requirements.
- `Lantern.HA.absent_d4_checkpoint_refuses_enrolled_open`, `Lantern.HA.frozen_d4_checkpoint_refuses_enrolled_open` and `Lantern.HA.enrolled_d4_open_requires_matching_checkpoint` verify the bound startup checks.
- `Lantern.HA.lost_authority_refuses_d4_selection_after_intent` and `Lantern.HA.unsettled_d4_author_intent_cannot_acknowledge` verify the final selection and acknowledgment checks.
- `Lantern.HA.d4_original_selection_binds_exact_prepared_checkpoints` and `Lantern.HA.d4_original_acknowledgment_cannot_substitute_another_cut` verify the exact ordinary write and its custody settlement.
- `Lantern.HA.create_original_requires_local_d4_admission` verifies that standalone Create uses ordinary D4 Original admission without a Delete deadline and refuses replicated and peer Create routes.
- `Lantern.HA.d4_prepared_selector_cannot_substitute_rebuilt_rows`, `Lantern.HA.d4_prepared_predecessor_stays_fenced` and `Lantern.HA.d4_exact_native_selector_still_requires_current_proof` check both sides of interrupted native selection.
- `Lantern.HA.d4_successor_requires_prepared_checkpoint` checks that even an exact successor needs an independently prepared custody checkpoint to resume selection or activate.
- `Lantern.HA.stopped_receipt_handoff_binds_profiles_and_conserves_original` and `Lantern.HA.stopped_receipt_handoff_retires_exact_in_horizon_union` verify Receipt identity, monotone time and exact retention. `Lantern.HA.stopped_receipt_handoff_anchors_donor_to_source` binds the canonical candidate to the exact frozen source coordinates and qualified sample. `Lantern.HA.stopped_receipt_handoff_refuses_pending_or_changed_inputs` and `Lantern.HA.stopped_receipt_handoff_requires_exact_settled_successor` verify configuration and custody across the handoff.
- `Lantern.HA.d4_receipt_genesis_signs_the_exact_reserved_candidate` and `Lantern.HA.d4_receipt_genesis_activation_binds_the_exact_profile` tie the initial Receipt pair to its issuance and the native ledger.
- `Lantern.HA.d4_live_refusal_settles_exact_predecessor` and `Lantern.HA.d4_reopened_predecessor_cannot_settle_refusal` distinguish the live owner's definite outcome from an unresolved reservation on reopen.
- `Lantern.HA.d4_first_authority_rejects_substituted_predecessor_or_reused_identity` and `Lantern.HA.d4_first_authority_requires_sequence_one_and_absent_donor_origin` check independently pinned predecessor authority and fresh Origin admission.
- `Lantern.HA.d4_genesis_refuses_existing_history` and `Lantern.HA.d4_genesis_retry_requires_same_selected_certificate` check the empty-history activation and interrupted-retry boundary.
- `Lantern.HA.admitted_relay_binds_issuer_independently_of_hop` and `Lantern.HA.relay_reprojection_preserves_signed_original` distinguish the author from the authenticated relay and check unchanged signed evidence across replica projections.
- `Lantern.HA.unverified_relay_refuses_d4_author_fence` requires verified retained evidence before issuing an author fence.
- `Lantern.HA.unsigned_or_changed_cohort_cannot_relay_d4_original` and `Lantern.HA.current_roster_lease_does_not_extend_d4_coverage` check the separate Original signature, signed cohort and lease requirements.
- `Lantern.HA.same_cohort_renewal_preserves_data_authority`, `Lantern.HA.advanced_lease_cannot_roll_back_cohort` and `Lantern.HA.missed_withdrawal_cannot_reuse_prior_data_authority` check the independent version floors and restarted cohort binding.
- `Lantern.HA.local_success_allows_a_stale_peer`, `Lantern.HA.failover_to_another_endpoint_is_status_only` and `Lantern.HA.stale_backup_or_live_old_origin_cannot_reactivate_epoch` verify acknowledgment and destructive-recovery boundaries.
- `Lantern.HA.missing_final_origin_witness_cannot_authorize_rebind` and `Lantern.HA.fenced_origin_cannot_rebind_with_older_sequence` verify the Origin rollback rule.
- `Lantern.HA.native_peer_start_requires_bound_custody` and `Lantern.HA.native_peer_start_refuses_fresh_receipts_and_unverified_graph` verify startup for every cohort size, configured custody, matching Graph identity and certified existing state.
- `Lantern.HA.prepared_genesis_requires_exact_request_and_workload`, `Lantern.HA.prepared_genesis_carries_one_time_owner_into_serving` and `Lantern.HA.prepared_oidc_genesis_reuses_provisioned_control_time` verify the exact handoff and the same owner across activation and serving, including OIDC control binding.
- `Lantern.HA.prepared_genesis_custody_binds_exact_native_target` binds the prepared terminal custody to the exact initial native selection.
- `Lantern.HA.oidc_receipt_preparation_persists_the_same_qualified_upper_bound` checks the exact Receipt profile and persisted clock from the stopped control owner's qualified interval.
- `Lantern.HA.configured_receipt_qualification_requires_one_native_cohort_and_six_owners` checks that configured-source evidence binds each ready Receipt peer to one selection and that its six owners meet the aggregate acquisition budgets.
- `Lantern.HA.oidc_configured_graph_only_requires_signed_cohort_and_six_owners` checks the matching signed GraphOnly cohort, public and private wire evidence, and shared acquisition bounds.
- `Lantern.HA.off_configured_receipt_qualification_preserves_stopped_origin_and_clock` and `Lantern.HA.off_configured_receipt_qualification_checks_both_wire_surfaces` bind the OFF Receipt initialization, serving cut and wire evidence.
