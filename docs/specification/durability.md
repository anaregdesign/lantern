# Durable ownership and recovery

This chapter specifies the durable Server for standalone and HA, with GraphOnly
or Receipt mode. OFF and OIDC retain their configured authority and disclosure
rules. Core owns logical Graph rules and bounded plans. Server admits work and
owns the final mutation outcome, replication and lifecycle. Physical adapters
encode ordered rows, select application generations and hold pins. Tarp provides
opaque durable rows, atomic storage updates, pinned reads, compaction and native
images. Lantern decides which application rows expire or are eligible for
retirement and issues the corresponding writes. Engine maintenance preserves
the committed key/value view and the views guaranteed by active pins. Each node
owns its own persistent Tarp directory. See the
[storage engine contract](../specification.md#storage-engine-and-application-authority),
[#2415] and [#2416].

On reopen, Tarp checks the storage format and opens the selected physical
state. Lantern interprets the stored rows, validates its application selector,
checks the replay, Search and authority evidence and controls readiness.
Lantern owns the entire recovery decision even when Tarp reopens successfully.
Apply the same division to a copied native image and to compaction.

[#2415]: https://github.com/anaregdesign/lantern/issues/2415
[#2416]: https://github.com/anaregdesign/lantern/issues/2416

## Committed state and admission

A **cut** identifies one selected generation and revision. It includes Graph
rows and their co-published topology and causal projections, eligible Receipt
evidence and its clock, contiguous Origin progress and HLC, the committed Relay
position and retained bytes, and the Graph-side Search change journal or rebuild
boundary. The derived Search index has an independent storage lifetime and
must prove its base and applicable suffix against the admitted Graph cut.
A public read uses a single certified cut for each attempt, with one observation
time and authorization context. A reader of an older certified cut retains its
pin until the last consumer has released it.

With fixed configured budgets and admitted concurrency, growing retained data
and history must not require a proportional increase in application state or
peak workspace. Durable, ordered state includes Vertex attachments, Sources,
adjacency, causal floors and deadlines, Receipt and Origin evidence, and
retained history. Production callers use durable point reads and range iterators
with bounded pages or bounded batches. One maximum admissible row and its
simultaneous copies must fit the applicable budgets, or admission must refuse
before materialization. Large plans that cannot be streamed or paged within a
memory limit require separately charged, rewindable storage. Incomplete runs
stay hidden.

Charge separately for operations, queued work, maximum decoded and encoded row
copies, detached results through transport completion, subscribers, active and
retired pins, staging, cache entries, and maintenance. Per-request limits and
aggregate limits apply together. Budget dimensions such as bytes, descriptors,
worker slots and pins cannot cancel one another. Charge both cuts during
replacement, both runs during a merge, and both objects while a replacement and
an old borrower overlap. A reservation remains attributed to its owner until
verified transfer, cleanup or release. Cancellation must eventually drain
cancelable work and waiters even under saturated admission. Accepted work,
mandatory repair, acknowledgment of release, and bounded reclamation must be
able to progress without taking a fresh foreground slot. If capacity is absent,
refuse fresh work without changing committed state. Apply bounded work limits to
CPU/time and skipped or denied rows as well as rows emitted.

Use Tarp's own value and index caches for storage reuse. A shared Lantern LRU
may reuse decoded or derived work. Each consumer owns validity and invalidation
by store, generation or proved narrower version, observation time, TTL and
authorization scope. Cache bypass, miss and eviction cannot change the result,
the work-limit decision or the authority of accepted and repair state. Charge
evicted entries while a borrower holds them. A decoded Vertex cache reuses only
the decode after authorization, work admission and exact attachment verification.
Its entry binds the store, generation, identity, authoritative time metadata
and payload from the verified attachment. The point read evaluates liveness at
the admitted observation and detaches its result before releasing the cache's
ownership. Compare Tarp alone and Tarp plus Lantern LRU at equal total memory
budgets after functional cutover and removal of superseded production paths.

Attribute live and peak Go heap, Tarp overhead, RSS, cgroup memory and the
filesystem page cache separately. A logical charge is a bounded accounting
measure. Actual resident memory, allowable disk capacity and elapsed recovery
time require runtime evidence.

## Mutation publication and interruption

The Server's unique publication owner validates input and authorization,
classifies duplicate or conflicting intent, acquires the necessary reservations
and prepares a reversible proposal from a certified cut. A proposal records the
exact public result and immutable original evidence, the exact accepted Graph
effects, and the matching Receipt, Origin/HLC, Relay and Search-journal update.
The owner can recompute an unapplied plan from a fresh admitted cut. Repair of a
committed Original uses the original effects and bytes, including no-op
positions, the original time sample and exact Add result bits. Repairs never
re-evaluate the origin's public authority or recompute the result from today's
Graph. Current authority still determines disclosure.

At the irreversible attempt the owner must have prepared the final envelope,
reserved or independently proved the resources for any subsequent mandatory
work, and checked cancellation of the reversible stage. From that point the
attempt and its repair settle independently of the network request. No result,
Graph side effect, Receipt, Origin advancement or CDC entry becomes visible
separately.

| Outcome of the storage selection | Required outcome |
| --- | --- |
| Canceled before the attempt or proved definitely unapplied | Discard the stage, return a typed refusal and keep the previously selected cut. A fresh attempt may start on a fresh certified cut. A peer may keep the immutable, explicitly unapplied delivery only within its admission. |
| Selection and visibility complete | Publish the whole cut and answer from its Original. The result stays committed after cancellation, a failed response write or a lost client acknowledgment. |
| Selection indeterminate | Preserve the candidate, its Original and recovery ownership. Fence public graph/receipt operations, exports and relay until durable evidence determines the selected cut. Do not reuse a possibly committed sequence or treat the operation as a definite refusal. |
| Selection proved committed but visibility interrupted | Preserve the selected cut and exact Original. Fence until replay or reopen has completed visibility for that cut. Do not retry as absent. |

Receipt clock high-water is monotonic and can advance through its own durable
clock maintenance without selecting an operation. A clock-only observation
cannot create a Receipt, Graph event or Origin/Relay advancement. Public
readiness still requires the selected Graph cut and independently advanced
clock to be certified together.

## Receipts and continuity

Receipt identity binds deployment epoch, operation ID, ordered group and item
position/count, and the canonical typed intent. Authenticate originals, enforce
the configured epoch policy and deadline, and use a certified lookup by ID.
The result and accepted-effect bytes are immutable. A matching retained
original with current mutation authority resolves before new-operation
admission. Callers with full disclosure authority receive the exact prior
result. Other authorized callers receive typed blind acceptance where the
operation permits it. Blind replies do not distinguish confirmed results
from private identity conflicts or missing evidence. An intent conflict
refuses without mutation. Status requires independent Data read admission.
A known row must bind the original logical Vertex or both Edge endpoints,
including when the caller has whole-domain grants. Native startup and
Snapshot transfer require this provenance before accepting an active or
retired row. Whole-domain read permits disclosure of verified absence.
An absent ID is
eligible for new execution only in the active epoch, during its retention
window, with the original endpoint continuity and current authorization.
An expired, retired or unprovable identity cannot execute as new work. Known
retired results may be disclosed only under current policy. Loss of proof is
reported as no longer provable, with the prior outcome unknown. Receipt
continuity applies to the operations explicitly supporting it, including
no-op results, and does not infer exactly-once execution across independent
partitioned nodes. After a possibly sent operation, the SDK may retry that
same immutable ID for execution only at the original endpoint and with
proved continuity. If affinity or continuity is unknown, it uses status
reconciliation only. Another authorized endpoint can still return a retained
matching Original.

An explicit fresh bootstrap establishes a new eligible epoch under its
configured policy and authority. Restart reopens the existing state and
retains its authenticated epoch only when its in-horizon evidence is complete.
A signed complete Receipt Snapshot may establish the certified active epoch and
policy with its required retained evidence. A stale image alone must not
re-activate an earlier epoch. A lower incoming Receipt clock requires proof
that the receiver has no installed baseline, accepted Receipt, Origin, Relay,
Graph row or retired D4 evidence. Preserve the higher local clock in that empty
receiver and compute retained outcomes at that clock. Source contribution
identity is independent from receipt operation identity, so deleting a Source
cannot rewrite the Add Original. Active and retired catalogs, including
deadlines, are durable and queried by bounded lookup or ordered verification.
For each retained retired row, persist its exact epoch, group, position and
count posting and its contribution identity posting when present. Verify each
posting against the primary row and use the ordered posting range to require
one count per group, unique positions and exact cardinality. Verify committed
retired relationships directly on the pinned cut. Build and validate the
postings in Lantern before selecting an incoming image.

Release expired physical rows in bounded turns without changing the
high-water or expanding old-ID eligibility. Ordinary reclaim visits one
retired policy at a time and removes a bounded prefix of rows ordered by
deadline within that epoch. Remove the
policy in the same commit as its last row and update the retired witness and
postings atomically. A pinned predecessor keeps its own policy, rows and clock.

## Replication and Snapshot

A local success acknowledges the local certified commit. HA uses async
authenticated fan-out and each receiver owns its own accepted outcome. Peers
use their private workload identity, signed membership and approved origins.
Public watch and backup APIs carry independently authorized projections only.

An authenticated relay envelope names its Origin, monotonically allocated
contiguous sequence, original HLC and exact canonical evidence. Verify identity,
authority, scope, format, order and same-ID evidence before Apply. Accepting an
out-of-order frame for bounded waiting does not update the committed frontier.
Keep enough separately charged work to admit the legal next contiguous record
or refuse speculative future work. A duplicate with matching evidence does not
re-execute. Contradictory evidence is rejected. Advance Origin and Relay only
with the committed effect, including admitted no-op outcomes. Reply to
replication from one certified contiguous prefix. Retain the configured bounded
Relay window and keep any history proof needed beyond it in durable, ordered
storage. A gap beyond certified retained history requires a new verified
Snapshot. Public CDC uses request/policy-bound opaque cursors, not private
Origin positions or private Relay envelopes.

The producer pins the certified GraphOnly or Receipt image and reserves its
bounded exact live tail from the same responder and capture cut. The receiver
negotiates an explicit supported private format, validates ordered, framed and
authenticated content, and stages the candidate in a hidden generation. For
Receipt mode the image carries exact Original and active/retired policy evidence,
clock, contiguous Origin witnesses and the shared cutoff. Validate identity,
namespace, selected rows, digests, epoch, HLC, Relay/Origin consistency and Search
evidence as applicable before selection. Use point lookup, streaming joins,
bounded scratch and an exact candidate witness. Bind tail resumption to the
same authenticated responder, cut and reserved position. The next sequence
must be contiguous. A mismatched, truncated, invalid, over-limit or unsupported
candidate fails before selection and leaves the installed cut unchanged. If a
valid image was already selected, a subsequently invalid tail leaves that cut
and any already committed prefix intact. No unsigned, older-format or
receipt-less fallback may stand in for a valid managed Receipt install.

At the historical-to-live Resume handoff, keep only requester Origin positions
ahead of the donor's certified cut. Charge the original and replacement while
both are retained. When continuation cannot be established, release bounded
temporary work and require a new authorized attempt or a verified Snapshot
according to the proven gap. Slow, canceled and departed peers release their
live ownership when handlers and borrowers have actually drained. No
subscription or peer retirement may accumulate a permanent resident owner per
historical Origin.

## Opening, maintenance and Backup

Readiness is published only after a process verifies the physically selected
generation, completes mandatory replay or repair and validates that Graph,
Receipt result and clock, Origin, Relay and Graph-side Search evidence agree.
Search observes a certified base/suffix or follows its declared rebuild and
unavailability contract. Validate the configured workload and public
authorization authority independently. The selected revision is the only
basis for new visibility. A definite pre-selection refusal leaves the old cut
selected. If the process stops after actual selection, recovery proves and
opens the new cut. Check the selector and manifests before considering any
candidate disposable. Missing, corrupt, foreign or unsupported state fails
closed. An explicit fresh initialization of an empty directory has distinct
admission and authority from restart. Do not fall back to a fresh state after
failed recovery.

Managed Graph startup verifies the selected Source order, Edge topology and
causal witnesses before materializing Graph data. An existing cut with missing
durable projection evidence is refused before loading Vertex or Edge
descriptors. The provider may rebuild bounded derived indexes from the selected
rows before taking the recovery pin. A pin for an existing cut requires its
own certified Source order to recover Edge state. Core can open an unmarked
active cut only after proving the Edge, Source and Source order families are
empty. Revision zero permits only the verified empty Graph bootstrap path.
Expiry normalization uses bounded ordered passes against the verified cut.

Native physical Backup is a Tarp image plus a Lantern witness binding the exact
pinned cut, scope, node, generation and ordered application evidence. Bind the
Origin count and proof root, the exact local author point, the latest local
Original digest and the independent Relay position. Prove the local point
from the selected root even when the author's last entry has left the retained
Relay window. For a Graph image enrolled in D4 author custody, the Lantern
manifest and physical witness also bind the independent checkpoint. Require
that checkpoint and its exact frozen cut before activating a same-Origin
restore. Readiness for new writes requires separately selected current
authority. An unknown local Original digest cannot authorize a same-Origin
continuation under D4 custody. Lantern owns producer admission, retention and
verified cleanup. Before copy it must
charge the encoded size of the same frozen Tarp image, witness and overlapping
catalog workspace against the configured budget. An underfit attempt leaves
previous recovery points intact. Publish only a fully verified new point, and
prune eligible prior points only after publication. The exact committed cut must
be verified again on restore before activation. Preserving receipt continuity
after data-volume loss requires independent evidence that this is the final
quiesced cut with every in-horizon acknowledged Original. A public logical
Backup exports the authorized live graph at a fixed cut and does not carry
Receipt/Origin continuity or authority for private recovery.

At standalone GraphOnly startup and during explicit stopped-node restore,
verify the native Backup catalog and required application witness before
staging. Admit the detached image against the destination filesystem's shared
scratch budget before copying it. Count the native image members and the
staging entries with bounded catalog inspection. Keep the charge through
Tarp copy, verification of the restored Lantern rows and custody, publication
by exclusive rename, and verification of staging disposition. Release the
charge after proving removal of the staged image or proving that the exact
image moved to the target and left an empty stage. Definite admission or
verification refusal preserves the source and any existing destination.
Uncertain image disposition retains ownership until its outcome is verified.
After process loss, an unresolved stage blocks a new restore to the same
destination until the operator confirms its disposition. A failed parent sync
after rename requires verification of the target before another attempt.
The configured quota covers the detached image. Generic Tarp verification,
rebuild and other engine workspace still require filesystem headroom.

A cooperating logical quota is not a filesystem reservation. Ordinary Tarp
open, rebuild, verification and maintenance can require actual filesystem
headroom. The target is acceptance with a verified durable recovery allowance
for any required later write, or a single durable selection that removes that
later write. Lantern owns this condition using supported storage primitives.
The contract requires no retired Tarp reserve format or hook. Temporary process
loss or actual filesystem ENOSPC must preserve the selected evidence and
resumable ownership. Failed reopen remains unavailable until capacity and a
certified complete reopen are established. Test logical quota refusal separately
from kernel ENOSPC and restart after capacity returns.

Keep a file-backed Origin image charged to its actual filesystem while it is
being built, selected or awaiting descriptor retirement. Fresh rotation and
Snapshot selection must fit both images before the candidate can replace the
selected one. Cold serving startup must admit its selected image before
readiness. Stopped verification of a selected cut reads the retained Relay
chain, both Original locators and the exact primary Origin frontier directly
from one pin. It does not build a serving Origin image. Each retained
Original has its immediate successor at a strictly later retained Relay
position or matches the selected terminal for its Origin, including HLC.
Both locator counts match the physically owned chain. This proof uses point
and ordered reads within a fixed decoded workspace, without a sort run.

Charge mandatory repair of a previously accepted Original to the same owner.
Accepted work bypasses fresh admission and reduces the capacity available to
fresh work until its files release. Memory-only Origin frontiers and
verification without spill carry no file reservation.

An ordinary write uses the native batch or bounded staged input on the active
generation. Definite native staged capacity refusal leaves the selected cut
unchanged. Refuse it as exhausted capacity unless a bounded preparation of the
same exact effect can fit the existing active write limits. Whole-generation
copies are reserved for explicit verified image transfer, restore and other
documented generation lifecycles. For enrolled D4, Lantern prepares physical
custody settlement for the exact native cut independently of Tarp. See the
[D4 custody contract](ha.md#node-recovery-and-destructive-loss).

Sweep expired and superseded rows against a fresh checked preimage using
bounded row, byte and time turns with fair resume. Keep exact deadlines and
causal barriers, and don't treat housekeeping lag as logical liveness.
Reclaim an inactive generation only after its last pin and pending lifecycle
owner release it. Charge active, hidden and retired generations, archive runs
and descriptors while they overlap. Cancellation can release reversible
candidate work. Ambiguous cleanup remains owned until verified. A definite
reclaim refusal preserves the selected cut and existing ownership. If Tarp
marks its owner unhealthy after a failed active DATA append, fence reads
through existing pins as well as new work. Keep pins charged through release
and preserve pending retirement across close and certified reopen.
Supported opens, restores and Snapshot receivers accept only the declared format and
current authority profile. Remove operational production readers and alternate
commit/repair coordinators that existed solely for retired contracts.

## Verification

The Lean model treats cut evidence, exact result bytes, authenticated inputs,
clock validity and physical selector certification as the contracts of the
corresponding adapters. It proves composition and observable consequences of
those contracts. It does not implement Tarp, cryptography, Go allocation
accounting, crash propagation, bounded liveness or benchmark comparisons.
Production validation must exercise those assumptions at the real storage,
transport, process and filesystem boundaries.

- `Lantern.Durability.authorizedDuplicateReturnsOriginal` proves that a live, authorized, matching Receipt returns the prior result bytes, even across a changed continuity marker.
- `Lantern.Durability.unseenRetiredReceiptCannotExecute` rules out new execution of a missing retired-epoch operation.
- `Lantern.Durability.retired_receipt_position_is_unique` checks that exact postings and a common group count bind one Original to each retired position.
- `Lantern.Durability.unseenExpiredReceiptCannotExecute` rules out new execution after an absent operation's deadline.
- `Lantern.Durability.reclaim_expired_retired_receipt_preserves_decision` proves that removing an expired retired row preserves the modeled replay decision.
- `Lantern.Durability.mutationAuthorityPrecedesReplay` rejects new execution and confirmed replay before lookup when write authority fails.
- `Lantern.Durability.blindReplayDoesNotDiscloseResultOrConflict` gives the same typed acceptance for undisclosed result, conflict and missing evidence.
- `Lantern.Durability.missingReceiptDoesNotDiscloseAbsenceToScopedReader` denies a scoped reader absence information when there is no resource evidence.
- `Lantern.Durability.unprovenReceiptCannotUseWholeDomainGrant` requires original resource provenance even when the caller has whole-domain authority.
- `Lantern.Durability.lowerReceiptBaselineClockRequiresPristine` verifies the empty receiver exception and preservation of its higher local clock.
- `Lantern.Durability.accountStepPreservesLimit` proves that acquisition, release and refusal preserve every configured resource limit.
- `Lantern.Durability.replacementChargesBothWhileBorrowed` bounds both versions during overlap.
- `Lantern.Storage.verified_decode_matches_hit_or_eviction` and `Lantern.Storage.decoded_cache_preserves_refusal_and_liveness` check exact decode reuse and identical release with the cache bypassed.
- `Lantern.Durability.acceptedRecoveryChargeReducesFreshVolume` checks that charged recovery workspace can prevent further fresh volume admission.
- `Lantern.Durability.retainedHistoryDoesNotEnlargeAdmittedPage` bounds peak admitted page workspace for arbitrary-length durable histories.
- `Lantern.Durability.active_write_limit_preserves_predecessor` and `Lantern.Durability.active_write_never_changes_generation` check definite capacity refusal and active-generation publication.
- `Lantern.Durability.recoveryAllowanceSurvivesExecution` preserves the accepted owner's recovery allowance across any modeled execution, interruption and reopen.
- `Lantern.Durability.publicUsesExactlySelectedCut` establishes that a public view is an entire selected cut.
- `Lantern.Durability.definiteAbortLeavesPublishedCutUnchanged` preserves the previous selected and public cut.
- `Lantern.Durability.bothAmbiguousOutcomesFenceReaders` proves that loss of evidence on either side of selection fences readers.
- `Lantern.Durability.fencedReopenRetainsOwnerAndSelectedCut` preserves the candidate owner and physical settlement through reopen while readers stay fenced.
- `Lantern.Durability.postCommitRecoveryPreservesOriginal` retains the selected result and exact Original through post-commit interruption.
- `Lantern.Durability.openingCannotOfferUnverifiedCut` requires matching cut, replay, Search and authority evidence before renewed visibility.
- `Lantern.Composition.existing_managed_graph_requires_certified_topology` and `Lantern.Composition.managed_bootstrap_requires_empty_graph` verify the two managed Graph startup admission paths.
- `Lantern.Composition.unmarked_edge_recovery_requires_empty_active_cut` verifies when Core can recover without a Source order marker.
- `Lantern.Durability.reclaimCapacityFailureFencesAndKeepsOwnership` preserves the selector, held pins and pending retirement while an unhealthy storage owner fences reads.
- `Lantern.Durability.originCannotSkipGap` forbids exposing a queued future Origin sequence as committed.
- `Lantern.Durability.onlyCommittedContiguousOriginAdvances` constrains every Origin advance to the exact authenticated next sequence after a commit.
- `Lantern.Durability.missingSnapshotFormatCannotSelect` rejects omission in advertisement, request or header in either profile.
- `Lantern.Durability.receiptSnapshotRejectsGraphOnlyHeader` prevents a GraphOnly image from installing as a Receipt recovery.
- `Lantern.Durability.tailCannotChangeResponder` preserves the original responder binding when accepting a tail.
- `Lantern.Durability.tailAdvancesOnlyOnePosition` preserves scope and advances the tail by one position for each admitted frame.
- `Lantern.Durability.pinnedGenerationCannotBeReclaimed` forbids collection while an old generation is pinned.
- `Lantern.Durability.receiptEpochRequiresIndependentlyWitnessedCut` rules out retaining an epoch from an unwitnessed physical recovery point.
- `Lantern.Durability.advancing_and_pruning_relay_preserves_local_original` and `Lantern.Durability.unknown_local_original_cannot_resume_author` check the independent local author witness.
- `Lantern.Durability.underfitBackupLeavesRetentionUnchanged` preserves every prior recovery point on capacity refusal.
- `Lantern.Durability.underfitRestoreDoesNotStage` checks restore image admission against the destination's existing charges.
- `Lantern.Durability.restoreSelectionRequiresExactVerifiedCut` requires the staged image to match the exact source cut before certified selection.
- `Lantern.Durability.uncertainRestoreCleanupKeepsCharge` preserves ownership when staging cleanup lacks evidence.

[Lean model](../../formal/Lantern/Durability.lean)
