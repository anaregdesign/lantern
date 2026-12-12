# Graph identity and mutation contract

## Logical data

A Vertex is a record keyed by a nonempty UTF-8 string. Identity and prefix
matching use raw UTF-8 bytes. Case, normalization, embedded NUL and delimiters
have no special meaning. Logical data keys map only into the `data:` storage
namespace. For example, the public key `sys:example` addresses the data key
`data:sys:example`. Public requests cannot access a Security row. Key limits
apply to the public logical bytes. An Edge is identified by the ordered pair
`(tail, head)` of Vertex keys. Reverse pairs are independent and self-loops
are valid.

Vertex values retain their variant and payload. The wire variants are
`float32`, `float64`, `int32`, `int64`, `uint32`, `uint64`, `bool`, UTF-8
`string`, `bytes`, `timestamp`, `duration`, explicit `nil` and the unset
value. Explicit `nil` and unset are distinct wire representations of a
present Vertex without an ordinary value. `false`, zero, the empty string
and empty bytes also belong to present Vertices. Explicit `nil` carries
`true`. The Server and SDKs preserve the requested type, including the exact
integer width and raw floating-point or opaque bytes where the operation
requires exact representation. Value timestamp and duration validity are
independent of the record deadline. Timestamp values use the protobuf calendar
range with nonnegative nanos below one second. Duration values use the
protobuf seconds and nanos bounds and matching component signs when both
components are nonzero. Lantern applies the same value checks to ordinary and
Receipt-backed writes, replicated effects, private Snapshot transfer and
recovery. Restore verifies stored Vertex values before publishing the
destination. Durable mutation frames reject unknown protobuf schema fields.

On the graph wire, an omitted expiration means permanent. A supplied
expiration is an absolute timestamp, with liveness defined by `observation
< expiration`. Equality is expired. Invalid timestamps and the explicit
Go zero-time sentinel are rejected at ingress. Epoch and pre-epoch
expiration remain supplied deadlines, so they are expired at a later cut.
Core convenience APIs that accept a configured default TTL resolve it before
forming an absolute deadline. An admitted operation uses one time sample for
its logical liveness decisions. Native qualified time supplies the appropriate
certified interval or monotone high-water where required. Reclamation can
lag expiration, and a physical row or cache hit cannot make an expired record
live again. A configured causal retention window can constrain supplied finite
deadlines.

## Vertex mutations

- `PutVertex` and `PutVertices` replace a Vertex's value and deadline. A
  causally admitted live write produces `APPLIED_AND_LIVE`. A superseded
  write leaves the selected state unchanged and produces `SUPERSEDED`.
- `if_absent` checks liveness at the item's turn before considering the
  candidate expiration or causal transition. An existing live Vertex,
  including one left by an earlier item in the batch, yields
  `CONDITION_NOT_MET` and keeps its exact value and deadline.
- An admitted born-expired Put removes the live payload, creates no new live
  Vertex and yields `EXPIRED`. Its causal barrier survives ordinary TTL
  collection. An equal-or-newer live Put can supersede that barrier. An
  admitted exact Delete can replace the barrier with a bounded Delete marker
  even when its `existed` result is false.
- `DeleteVertex` and `DeleteVertices` remove a Vertex at the exact identity.
  Their booleans observe the live state at each request position, subject to
  causal admission. A duplicate after a completed deletion observes absence.
  A Vertex expiration or deletion hides incident edges immediately through
  endpoint liveness. The durable lifecycle removes only the incident state
  covered by the causal effect. Independently live protected Sources whose
  endpoints are unavailable can remain durable and hidden until their own
  expiration or causal removal.

## Edge Sources and mutations

An Edge can hold a reset Source from Put and additive Sources from Add. A
Source carries a finite binary32 weight at public ingress and its own deadline.
Confirmed effects and Backup projections can carry non-finite derived values.
The canonical fold uses live Sources in ascending HLC order. At equal HLC the
reset Source is first, then local Adds in ordinal order and identified Adds in
lexicographic contribution-ID order. Start at binary32 zero and add once per
Source, rounding to binary32 each time. This order is part of the contract
because the arithmetic can round, overflow or cancel. Refold surviving Sources
using that order after expiry or removal. A visible Edge needs both live
endpoints and a nonzero folded weight. Its returned expiration is the latest
live Source deadline, or permanent if any live Source is permanent. An earlier
Source deadline can change the weight before that returned expiration. Zero
folds, hidden endpoints and retained D4 markers can leave authoritative
Sources or causal evidence in storage.

- `AddEdge` and `AddEdges` add distinct Sources. A supplied nonzero opaque
  24-byte `ContribID` identifies one Add on this directed pair while the
  contribution is retained and live. Repeating it keeps the existing Source
  and returns the current local fold for a receipt-less call. Absent or all-zero
  IDs in ordinary Add mean additive execution without client deduplication.
  Replication gives an unkeyed accepted effect a stable origin/sequence/item
  identity so redelivery does not add it twice. A receipt-bearing Add requires
  an explicit nonzero ID at every position and binds it to the receipt
  operation and intent. An exact retained receipt retry returns the original
  result bits, including a non-finite result, regardless of intervening changes.
  An expired new Source adds no live weight. Durable processing may still
  record the accepted effect and relay/Origin outcome.
- `PutEdge` and `PutEdges` install the winning reset at HLC `R`. The reset
  replaces the prior reset and all Add Sources with HLC at or below `R`.
  Sources strictly newer than `R` survive. A born-expired Put installs the
  same causal barrier without a live reset payload. `EXPIRED` describes the
  input's effect even if newer Adds still make that Edge visible. Repeating
  an isolated Put with the same weight and absolute expiration yields the
  same logical value. Under concurrency a later Put has a new causal order
  and can supersede Adds learned after the first Put.
- `DeleteEdge` and `DeleteEdges` accept an exact causal reset with no payload.
  The same strictly newer Source suffix survives. Under positive D4, accepted
  missing identities can leave a bounded reset tombstone. `existed` describes
  the bucket observed at that request position with causal admission, including
  cases in which newer surviving Sources keep the pair live. This is a different
  observation from a public `GetEdge` after deletion.
- `DeleteEdgeContribution` and `DeleteEdgeContributions` require causal
  sequencing, positive D4, and an exact nonzero 24-byte Add ID, independently
  of the optional receipt operation ID. Each admitted item removes only its
  named Source and leaves the reset Source and other Adds intact. A missing or
  duplicate target can install a retained D4 marker. While live, it suppresses
  delayed Adds of that same identity irrespective of their HLC. `existed` is
  true only for a live Source removed at that position. Expiry alone creates
  neither a synthetic Delete nor a CDC mutation.
- A standalone `CreateEdge` or `CreateEdges` takes a finite, nonzero weight.
  A born-expired input yields `EXPIRED` before endpoint and collision checks.
  Otherwise both endpoints must be live, or the item returns
  `ENDPOINT_NOT_LIVE`. Any live Source represents a collision and yields
  `EDGE_EXISTS`, including when the aggregate weight is zero. A successful
  item changes only the pair and its derived state, then yields
  `CREATED_AND_LIVE`. A later duplicate observes the earlier creation.
  The Server refuses the entire Create family in HA until there is an
  approved distributed absence and arbitration contract. Standalone local
  atomicity supplies no such arbitration.

An accepted causal reset and its Source suffix are one effect. D4 markers
retain the origin's absolute deadline. Replay at the same HLC can retain or
shorten that deadline. Receivers do not mint a new retention period. Removing
or aging out a D4 marker is allowed only under the retention contract. Peers
that exceed it need verified reconciliation before historical state can supply
accepted work. A born-expired Put barrier follows its separate lifetime and
survives ordinary collection until a qualifying write replaces it.

## Endpoint policy and disclosure

OFF supports implicit endpoint creation for ordinary Add and Put. An admitted
live effect can create a present nil-valued Vertex with the Edge input deadline
when an endpoint is missing or expired. Existing live endpoints keep their
value and lifetime. A duplicate, causal refusal, or a born-expired effect does
not create endpoints. A private accepted effect replays its admitted endpoint
policy and any certified revivals. It cannot infer new endpoints from the
receiver's current state.

With Data authorization, Vertex mutation requires write for the exact Vertex.
An Edge mutation uses the one captured global endpoint mode. `RR`, `WW`, `RW`
and `WR` require the corresponding read or write grant on the ordered tail
and head. Grants union across authorized Roles. `RR` is the fresh default and
permits mutation with both reads. Read and effect disclosure require read on
both endpoints. Protected Add and Put require live endpoints for a live effect
at application. Their accepted effects never create, extend or resurrect a
Vertex. Existing-endpoint Create and mixed mutation Adds have the same
endpoint-preserving rule even in OFF. An admitted deletion can remove a
hidden retained Source or install a floor when its authorized endpoints are
dangling.

For exact batches, any denied identity causes rejection before lookup or
mutation. For collection operations, select the positive authorized subset
before counting, limiting or ranking. When an exact mutation is authorized
without complete read access, return typed whole-call blind acceptance, with
no counts, weights, TTLs, collision/existence flags or per-item outcomes.
Receipt replays and status preserve original intent and effects while checking
current disclosure. A response that hides an effect does not let the client
infer that effect from defaults or placeholders. An authenticated caller with
no valid grant is denied unless the active policy defines a public grant.

## Batches and prefix deletes

Every singular mutation is the one-item facade over the plural contract.
A validated request evaluates in request order at one local application cut.
Detailed outcomes are index-aligned even for duplicates, conditional misses
and expired inputs. Counts on exact Deletes equal the number of true
`existed` positions. The Server validates the complete request and reserves
work before irrevocable publication. A definite pre-publication refusal
leaves the selected state unchanged. A failure with an uncertain or already
committed durable result follows the recovery/receipt contract.

`DeleteVerticesByPrefix` and `DeleteEdgesByPrefix` select visible, authorized
matching victims in ascending raw key or `(tail, head)` order, with a bounded
limit. Zero limit requests the configured default. Both Edge prefixes must
match, and at least one must be nonempty. An empty Vertex prefix selects the
caller's authorized Vertex domain. Dry-run reports the selected count without
changing state. Actual deletion publishes only the exact selected identities
and their causal effects, rather than reserving the entire range or letting a
replica choose a different set. Future keys and floor-only identities outside
the selected live victims are outside this mutation.

`MutateGraph` requires a durable receipt group, one or more unconditional
Vertex Puts with unique keys followed by one or more explicit-ID Edge Adds
with distinct nonzero contribution IDs. Adds see the planned Vertex Puts at
the same application-time sample. Missing endpoints, invalid input, denied
members and a definite capacity refusal leave the whole local cut unchanged.
The origin publishes one local Graph/Receipt/relay outcome. Replicas apply
causal conflict rules per effect and retain the original intent and result
for relay/receipt. A mixed call does not order effects against all concurrent
origins as a single distributed transaction.

## Verification

[Graph.lean](../../formal/Lantern/Graph.lean) models time and causal stamps
as ordered natural numbers and Vertex variants as a typed sum. The model
uses one directed Source bucket at a time and passes binary32 operations
as exact bit-level primitives to the ordered fold. The adapter must certify timestamp order,
canonical Source enumeration, actual arithmetic, payload encoding and the
verified authorities used at admission. These proofs address transitions and
observations. Wire, storage, policy freshness, bounded implementation and
restart qualification require their corresponding production tests.

- `Lantern.Graph.deadline_exclusive` checks expiration exactly at the deadline.
- `Lantern.Graph.expired_stays_expired` checks liveness as the admitted time advances.
- `Lantern.Graph.explicit_nil_and_unset_are_distinct` checks the two value representations.
- `Lantern.Graph.explicit_nil_marker_admission` verifies the wire marker.
- `Lantern.Graph.admitted_value_is_exact` and `Lantern.Graph.invalid_temporal_value_is_refused` verify exact accepted values and refusal of invalid timestamp and duration payloads.
- `Lantern.Graph.conditional_put_keeps_live_vertex` checks that `if_absent` preserves the selected Vertex.
- `Lantern.Graph.born_expired_put_installs_floor` checks payload removal with a retained causal floor.
- `Lantern.Graph.stale_vertex_put_keeps_selected_state` checks stale-write refusal.
- `Lantern.Graph.duplicate_vertex_delete_reports_absence` checks the next exact Delete after a committed removal.
- `Lantern.Graph.page_boundary_preserves_ordered_fold` checks that the next page uses the exact previous accumulator.
- `Lantern.Graph.dangling_edge_is_hidden` checks visibility when either endpoint is unavailable.
- `Lantern.Graph.accepted_reset_preserves_exact_newer_suffix` characterizes every surviving Source.
- `Lantern.Graph.delete_masks_equal_or_older_source` checks that a reset without a payload masks through its own HLC.
- `Lantern.Graph.add_at_reset_floor_cannot_resurrect` checks the strict ordering of an Add after the applicable floor.
- `Lantern.Graph.retained_contribution_delete_blocks_delivery` checks D4 suppression of the matching Add.
- `Lantern.Graph.equal_delete_replay_cannot_renew_retention` checks that equal-HLC redelivery cannot extend D4.
- `Lantern.Graph.retained_duplicate_is_not_appended` checks the existing live-ID decision.
- `Lantern.Graph.contribution_delete_leaves_other_sources` characterizes the Sources outside the selected identity.
- `Lantern.Graph.rr_allows_read_grants_to_mutate` checks the `RR` permission rule.
- `Lantern.Graph.blind_edge_result_reveals_no_effect` checks that the blind result is independent of the effect.
- `Lantern.Graph.protected_edge_preserves_endpoint` checks that endpoint-preserving authority cannot create or extend a Vertex.
- `Lantern.Graph.implicit_edge_preserves_live_endpoint` checks the lifetime and value of a live endpoint under OFF implicit creation.
- `Lantern.Graph.edge_create_disabled_in_ha` checks refusal of existing-endpoint Create in HA.
- `Lantern.Graph.create_checks_source_liveness_not_fold` checks collision without any assumption about the folded weight.
- `Lantern.Graph.refused_batch_leaves_selected_state` checks definite no-effect refusal.
- `Lantern.Graph.batch_results_are_index_aligned` proves result length for any successful sequence of item plans.
- `Lantern.Graph.prefix_victims_are_admitted` checks that each victim was visible, scope-authorized and matched the requested prefix.
- `Lantern.Graph.prefix_victims_respect_limit` checks the effective selection limit.
