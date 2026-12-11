# GraphStore reads and visibility

An admitted read observes one certified local graph cut and one expiration
instant. A cut identifies an immutable generation and revision of the logical
Graph. The Vertex and Edge returned for any position in a request come from
that cut. A bounded read can retry on a newer certified cut during publication.
Only the successful attempt supplies results. A healthy, previously certified
cut is also eligible when its borrow and publication rules permit it. A read
fails closed if its cut cannot be certified during publication or recovery.
HA reads observe the local node and follow the replication convergence
contract.

For each attempted cut, the operation owns the pin, work, decoded payloads and
the detached response. Release the pin after all attached values and keys are
safe to encode. Charge the live response through transport serialization.
Cancellation, deadlines, input rejection and work or workspace exhaustion
return typed errors. A failed unary read publishes no partial page or
continuation. Streaming calls have their own completion and checkpoint rules.

## Data access

The Server fixes the logical graph, current authenticated scope and request
policy before calling the Graph read plan. OFF uses its explicitly configured
data plane. OIDC authorizes `Data/read` by the union of current Role grants
matching the logical key. A missing grant refuses access. A literal prefix
limits the selection within that authorization domain. Physical row keys,
internal system state and peer replication are excluded. Graph storage,
caches, cursor possession and the Edge write endpoint mode cannot grant read
access.

Authorize an exact batch completely before any presence lookup. An Edge
requires a read grant on both endpoints, including when the requested Edge is
absent. A collection intersects its prefix and namespace with allowed key
ranges before counting, selection, ranking, path expansion, or creation of a
continuation. Check applicable authority again at the output boundary. Physical
work can include skipped and excluded rows and still consumes the configured
work limits. Use cut-relative liveness, including expired-as-absent at the
deadline and the explicit nil value of a live Vertex.

## Point, scan and count

| Operation | Contract |
| --- | --- |
| `GetVertex`, `GetEdge` | One-item facades of their plural RPCs. A permitted missing or expired identity maps to `NOT_FOUND`. An Edge is the exact current folded result with its expiration. |
| `GetVertices`, `GetEdges` | Partition the requested positions into found values and missing identities from one cut. Duplicate requested identities retain their multiplicity. Match found values to their logical keys or ordered endpoint pairs. |
| `ScanVertices` | Full live Vertex values matching a literal prefix, including an empty prefix. Ascending raw logical-key byte order by default, descending when requested. |
| `ScanVertexKeys` | Keys only, in the same order as the Vertex scan. Requires a non-empty prefix and its own cursor kind. |
| `ScanEdges` | Live folded Edges in ascending raw `(tail, head)` byte order. Both endpoint prefixes apply. An empty prefix leaves that endpoint unrestricted. |
| `CountVerticesByPrefix` | Exact count of authorized live Vertices matching the prefix at the request cut. The count is independent of the scan page size. If the operation cannot finish within its admitted resources, report a failure. |

Scan requests use a server default page size for zero and clamp larger sizes
to the configured maximum. The continuation is opaque and resumes strictly
after the last emitted identity in the chosen direction. Non-empty scan
continuations require the current cursor format and RPC kind. Vertex cursor
direction must be explicit in the cursor. A client may omit the direction on
the request to select the ascending default. Unrecognized directions fail with
`INVALID_ARGUMENT`. In the production public
namespace, a cursor is authenticated and bound to the endpoint, namespace,
request selector and direction, and any applicable Principal and policy scope.
Each later scan page captures its own cut. Inserts, deletes and expiry may
change the set between pages. An empty returned cursor signals completion of
that scan at the current cut.

## Degree and traversal

`TopVerticesByDegree` requires a non-empty candidate prefix. The prefix
selects candidates. Incident Edges can have an endpoint outside the prefix
when both endpoints are live and readable in the admitted graph. All results
use the same cut and expiration instant. OUT counts tail incidences, IN counts
head incidences and BOTH adds them. A self-loop contributes twice to BOTH.
The response reports the count and sum of live Edge weights, ranked by the
selected count or weighted metric descending with raw key bytes ascending for
ties. Default direction is OUT. Result count is clamped. The read plan uses
bounded outgoing and incoming access and accounts for inspected candidates and
adjacency.

`Illuminate` evaluates one of the typed BFS, Personalized PageRank (PPR) or
local-community families. A readable seed outside the supplied prefix may
anchor a traversal. Liveness, namespace and read scope still apply to the
seed. An admitted missing seed yields an empty graph. Traversable paths stay
within the live, readable induced graph, with the request-prefix exception
limited to that seed. Apply selection before the per-hop limit, scores and
reduction. Raw, TF-IDF and BM25 Edge weighting are supported. Shared statistics
are from the admitted graph's corpus. Directed tree reductions never add an
input Edge the selected graph lacks.

- BFS uses positive depth and fan-out, with the requested minimize or maximize
  objective for per-hop selection and optional rooted tree reduction.
- PPR returns a seed-anchored relevance star with scores as synthetic edges.
  These scores describe a derived result and do not establish stored edges.
- Local community uses a local PageRank push and conductance sweep. It returns
  the induced subgraph of the selected members, or a requested tree view that
  keeps individually selected but unreachable members as isolated vertices.

Count candidate, adjacency, frontier, optimizer and output work even when
results are small. Bounds on the admitted work cannot be inferred from the
requested fan-out or result limit. Limit exhaustion is a failure, with no
partially ranked or traversed unary Graph.

## Search

`SearchVertices` computes full-text membership over the current key and value
projection, restricted to authorized, matching, live candidates at a
certified cut. The derived index can be used only with the Graph revision and
journal coverage that prove its result. Index capacity refusal during
admission leaves the selected write state unchanged. Disabled indexing,
disabled phrase positions and an incomplete index have distinct typed
failures. An empty or unanalysable query over a serving index returns no hits.

When the derived store requires reopen, release its old reader ownership and
return the typed incomplete-index failure until Lantern certifies the base and
its accepted Graph journal suffix or completes a rebuild. Reopening the derived
store alone is insufficient evidence to serve Search. Exact Graph reads still
use their independently certified cut.

Key and value-field indexing, Unicode normalization, language channels,
field-local BM25, positions and the ranking ties follow the
[Search reference](../search.md). Membership supports any, all or a minimum
number of distinct terms. Phrase requires adjacent positions in one field
instance and rejects conflicting membership or prefix/fuzzy options. Prefix
expansion and bounded fuzzy expansion affect membership before ranking.
Invalid options fail explicitly. The stable total order is score descending
with raw key bytes ascending for ties. Statistics belong to the existing
graph/index corpus. Private data in that corpus can affect scores and order
without becoming a candidate. Independent graphs and system metadata never
share this corpus.

`KEY_SCORE` omits the value and TTL. `FULL_VERTEX` hydrates the exact Vertex
version selected during ranking on the same Graph cut. If the backend cannot
prove the attachment, it omits it and reports the typed projection failure.
Output limits, session count and bytes bound the retained ranked prefix.
Continuation pages use that retained selection and its selection-time
liveness. Later writes and expiry affect fresh searches. Bind the opaque
cursor to the originating endpoint, applied Search configuration, request
options, effective page size, projection, and the applicable current namespace,
Principal and policy scope. A stale evicted or expired session needs a fresh
search, and an invalid binding must never silently start one. A
`continuation_limited` terminal page reports retained-prefix exhaustion
without claiming exact total hits. Other work-budget failures, admission
saturation and deadlines have typed status and produce no partial page.

## Exports, change stream and status

`BackupSnapshot` exports live Vertices and folded Edges on one pinned cut.
Its optional prefix and read scope apply to both endpoints. A successful
logical stream is referentially closed. Edge folding uses the pinned Source
order. Without an order marker, the Edge scan must prove that the requested
tail prefix contains zero primary Sources. This requirement includes
expired Sources and Sources whose weights would cancel. Replay through
ordinary write RPCs requires values accepted by those RPCs. Finite Edge
Sources can fold to a non-finite weight. The export preserves that result, and public Put rejects
it as a new Source. Use the applicable verified recovery profile when exact
durable state must be restored. The production path
streams bounded work from the pinned store, with admission retained until
the pin, scratch and transport ownership settle. Treat interrupted streams
as incomplete. [Physical Backup and signed Snapshot](durability.md) have
separate recovery contracts.

`WatchChanges` returns scoped identity invalidations for committed Data. Both
projections require the applicable `Data/read` grants. A value projection may also carry the current local live image, when proven
authorized and available. Deletes, expiry and concurrent replacement can
require refetch. Both endpoints must be permitted even for an invalidation of
a deleted Edge. Bootstrap opens an atomic tail while the client rebuilds its
authorized cache. Resume requires the bound opaque checkpoint. Checkpoint
progress is encrypted and does not reveal hidden raw log positions. Only the
last visible frame of a multi-frame committed mutation carries its
checkpoint. Commit that checkpoint after applying the whole visible frame.
Hidden-only commits do not emit an extra frame. A proven gap requires
authorized rebootstrap. Transport interruption can retry from the last
applied checkpoint.

Public clients and SDKs use `WatchChanges` for change observation, identity
projection and bootstrap. The private workload plane carries raw Relay as
full native mutation frames over binary protobuf. It owns per-Origin positions
and the signed Original evidence carried by those frames. The private adapter
refuses identity projection, bootstrap and other codecs before opening the
stream. The scoped change stream keeps the raw positions and proofs private.
An opaque checkpoint continues the public stream under its verified binding.

`GetServerStatus` and `GetReplicationStatus` are read-only operations
observations, gated by `Operations/read` in OIDC. Operation permission does
not authorize Graph or Security queries. Replication status diagnoses faults
even when the Graph serving gate is closed. Receipt capability and original
status preserve the separate resource and authority rules in
[the durability specification](durability.md).

## Verification

- `Lantern.Query.allows_never_crosses_namespace` proves the namespace component of read authorization.
- `Lantern.Query.denied_vertex_hides_presence` and `Lantern.Query.denied_endpoint_hides_edge_presence` prove exact-batch rejection independent of the presence of the requested identity.
- `Lantern.Query.authorized_batch_preserves_positions`, `Lantern.Query.authorized_edge_batch_preserves_positions`, `Lantern.Query.nil_vertex_is_present`, `Lantern.Query.deadline_is_not_live`, `Lantern.Query.edge_point_requires_live_endpoints` and `Lantern.Query.zero_fold_is_absent_from_public_edge_read` check exact result alignment and cut-relative liveness.
- `Lantern.Query.scan_page_has_scope_and_strict_resume`, `Lantern.Query.scan_page_never_exceeds_limit`, `Lantern.Query.edge_scan_resumes_inside_visible_intersection` and `Lantern.Query.hidden_vertex_does_not_increase_count` verify visibility, seek boundaries, page size and count exclusion.
- `Lantern.Query.selected_edge_discloses_only_live_readable_endpoints`, `Lantern.Query.path_has_no_hidden_bridge`, `Lantern.Query.hidden_endpoint_does_not_contribute_to_degree` and `Lantern.Query.self_loop_counts_twice_for_both` check induced graph visibility and degree incidence.
- `Lantern.Query.hidden_rank_does_not_consume_slot`, `Lantern.Query.ranked_page_preserves_relative_order`, `Lantern.Query.hydrated_value_matches_selected_revision` and `Lantern.Query.different_cut_cannot_hydrate` verify filtering before truncation, relative score order and hydration on the exact cut and version.
- `Lantern.Query.cursor_scope_change_discloses_nothing`, `Lantern.Query.expired_session_cannot_resume` and `Lantern.Query.search_continuation_uses_retained_order` verify the logical cursor and retained-session guards.
- `Lantern.Query.exhausted_read_cannot_release_partial_page` and `Lantern.Query.uncertified_read_cannot_release_page` verify rejection without leaking a unary response.
- `Lantern.Query.derived_outage_preserves_certified_graph_reads` and `Lantern.Query.reopened_search_requires_certification` check independent recovery and Search readmission.
- `Lantern.Query.unmarked_fold_requires_no_primary_sources` checks the empty tail-prefix exception for Edge folding.
- `Lantern.Query.change_edge_requires_both_reads_even_after_delete` and `Lantern.Query.complete_change_frames_keep_only_final_checkpoint` verify Edge invalidation scope and final-frame checkpoint ownership.
- `Lantern.Contract.native_relay_requires_signed_peer` and `Lantern.Contract.scoped_watch_requires_verified_binding` check the native workload route and the public stream's admission binding.
- `Lantern.Contract.native_relay_requires_binary_mutation` checks the private stream's full-mutation encoding and rejects bootstrap at its admission boundary.

The model takes authenticated scopes, an immutable certified view, complete
ordered index inputs, certified nonzero Edge fold flags and explicit work
charges from their respective interfaces. It checks logical selection, projection, visibility and
continuation transitions under those inputs. Concrete cut acquisition,
namespace encoding, cursor cryptography, index completeness and ordering,
numeric ranking, payload budgets, and transport and stream failure behavior
require implementation evidence. The pinned cut and cursor models use
logical lists and leave physical materialization to that evidence.
