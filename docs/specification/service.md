# External service behavior

This page specifies the public RPC and client boundaries around the logical
operations in [Graph](graph.md) and [Queries](queries.md). The
[production profile](../specification.md), [security](security.md),
[HA](ha.md) and [durability](durability.md) contracts also apply.

## Public wire and capabilities

The public listener serves the declared protobuf Data RPCs through Connect,
gRPC over HTTP/2, and gRPC-Web on the supported listener and browser paths.
Use the configured TLS and authentication profile. Equivalent supported
encodings yield the same typed outcomes, authorization and absence semantics.
HTTP success, a transport connection, CORS or reflection cannot grant access.
Reflection is optional and describes public registered services. Raw Relay
`Subscribe`, counted Resume, signed Snapshot, physical Backup/Restore and
membership or quorum control remain on their own authenticated paths. Public
`BackupSnapshot` and `WatchChanges` have the scoped contracts in
[Queries](queries.md).

Use standard RPC status and bounded typed details at the protocol boundary.
Rejected input, unavailable authority or runtime, resource saturation,
cancellation, deadline, expected absence and authenticated data outcomes have
distinct meanings. A valid status protocol remains necessary with streaming
or HTTP responses that already sent headers. The exact Graph result and ordered
plural shape come from Graph, rather than from transport status alone. The
`GetReceiptCapability` endpoint requires the Data auth profile and returns only
certified policy, endpoint generation, time information and supported mutation
families. The public Receipt surface requires OIDC and the certified Receipt
runtime. In OFF, a deployment can own a durable Receipt ledger for private state
workflows and the public capability remains disabled. GraphOnly also reports a
disabled capability. A disabled capability carries no replay witness. Absent optional
Watch, Search or GraphMutation support confers no right to use that surface.
`GetServerStatus`, `GetReplicationStatus` and the capability calls are scoped
reads. They grant no control or authority by returning observations.

Owners are the [public listener](../../server/provider/public_listener.go),
[Connect adapter](../../server/service/connect.go) and
[protobuf contract](../../proto/graph/v1/graph.proto).

## Admission, framing and cancellation

Each request captures its applicable authority, policy, deadline and operation
limits. Bound transmitted frames and decoded content, including compressed
requests, unknown-length bodies and structural protobuf or JSON work. Quote
and charge decode, working buffers, materialization, encoding and concurrent
stream ownership before allocating or retaining work. A configured transport
limit or an optional token bucket is one layer of admission. The distinct
decode, storage work, response and shared process budgets still apply. Reserve
the peak of simultaneously retained representations during each handoff. An
unfunded increment is refused with `RESOURCE_EXHAUSTED`, leaving resources
already claimed by other work charged. No request can create an unbounded
wait queue on saturation. Health and named control paths retain their own
admission rules.

Request timeout and caller cancellation apply across the full path, including
pre-decode body reads and response delivery. Retain credit through a blocked
Send and through cancellation until the owner and borrowers have drained.
Limit queued stream work and keep stream/read delivery interruptible. A unary
read that cannot finish returns failure without a partial result. A stream can
already have delivered a prefix. A valid successful footer or continuation
has the operation-specific meaning in [Queries](queries.md). A missing,
invalid or unsuccessful terminal result cannot certify completion.

Logical refusal before mutation acceptance leaves the selected cut unchanged.
Cancellation, timeout, a dropped connection and response framing or send failure
after dispatch can hide a selected effect. They give no evidence of nonexecution.
An explicitly uncertain commit or interrupted publication follows the repair
and observation contract in [Durability](durability.md). Transport failure must
preserve established durable ownership and cannot turn an accepted mutation
into fresh work.

Owners include [public Data admission](../../server/provider/public_data_admission.go),
[unary capture](../../server/provider/public_data_input.go),
[wire limits](../../server/internal/rpcwire),
[query runtime](../../server/internal/query) and the
[stream cancellation adapter](../../server/internal/streamcancel).

## Readiness and drain

Public Health v1 and `/readyz` express routing eligibility for the current node.
Readiness follows the [HA criteria](ha.md#routing-and-partition-behavior), including the
verified serving cut, independent workload and applicable security authority,
bootstrap and replication evidence, and current drain state. Health is a
probe of that state. The result is never a lease or authorization for a later
application call. A reachable transport or liveness indicator only proves the
condition it observed.

At the start of drain, withdraw routing readiness. Keep the listener available
through the captured propagation interval for authorized, admitted requests.
Then stop accepting new traffic and join in-flight owners within the configured
shutdown policy. When a configured shutdown deadline elapses, close transport
connections to interrupt remaining handlers. Release runtime resources after
their borrowers drain, including on an early worker failure. Restart certifies
the physically selected cut before routing readiness can be restored. Drain
delay and shutdown budget are independently configured. Default settings come
from [the environment contract](../env.md), rather than a client wait guarantee.

Owners include [readiness](../../server/readiness),
[public Health](../../server/provider/public_health.go),
[drain orchestration](../../server/cmd/server.go) and
[listener shutdown](../../server/service/server.go).

## Client retry and resume

Every attempt shares the bounded logical call deadline and explicit attempt
policy. A configured retry policy may retry eligible transient errors for a
fresh read or a wire operation explicitly classified as replay-safe with the
same intent. Go's opt-in failover walks only its configured endpoints under its
method and classifier policies. A retry preserves the caller's cancellation,
credentials and scope. It cannot extend a server cursor or operation lifetime.
After dispatch, an unsafe Receipt-less mutation has one attempt. A contribution
ID constrains live duplicates and does not prove the safety of replay after
expiration or an intervening Delete.

After an ambiguous Receipt mutation, preserve the original operation IDs,
group, member positions, exact intent and bound responder. An SDK with certified
current continuity at that responder can make a bounded attempt with those
same IDs while the Receipt is still eligible. The offline status-first path
consults Receipt status before any eligible resend. If certified continuity is
unavailable, changed, or out of horizon, recovery is status-only. A confirmed
status is the Original result for that exact operation, subject to authority
and blind acceptance. `NOT_YET_OBSERVED`, another responder's local status, a
disabled capability, transport cancellation and timeout cannot authorize
resubmission using a new operation ID. An offline ID can be refreshed before
first dispatch only while durable provenance proves it has never been sent.

A continuation uses its original request shape and bound responder/scope where
the cursor contract requires them. Reconnect does not create broader access or
turn a rejected/expired cursor into a successful continuation. Use explicit
recovery under the specific scan, retained Search or `WatchChanges` contract.
SDKs apply their advertised support matrix. A shared wire protocol does not
make optional SDK features, offline replay or endpoint rotation universal.

Owners include [Go retry eligibility](../../sdks/go/internal/replay/request.go),
[Go failover and Receipt recovery](../../sdks/go/failover_receipt.go),
[Dart online transport](../../sdks/dart/lib/src/transport.dart), and the
[Dart offline repository](../../sdks/dart/offline/lib/src/repository.dart).

## Performance and measurement

Under a fixed supported configuration, growth in total graph size, Origin
history, rejected work or disconnected clients cannot by itself increase
per-process retained application memory without a separately declared owner
and bound. Point operations use admitted point access. Scan, Search, traversal,
CDC and maintenance enforce their operation-specific limits. Backpressure
refuses work when the configured budget cannot safely admit it. Demonstrate
steady operating load, overload and recovery from overload independently.
Neither bounded work nor a clean timing sample establishes a numeric SLO.

Declare the SLO and acceptance limits before running the measurement, with
the exact source and binary, workload and outcomes, application budgets and
limits, transport and auth mode, topology and selected profile, payload and
batch shapes, offered schedule, concurrency, deadlines, data residency and
warmup, storage, CPU and memory constraints, and concurrent maintenance.
Name each producer and stage and publish its steady window start, end,
repetitions and minimum useful sample count. Keep warmup, steady, overlap and
recovery windows separate. Include cold startup/recovery peaks and resources
pinned by slow or canceled clients where the workload claims those phases.
Verify accepted graph or receipt outcomes and retention behavior alongside
timing. Record process heap/RSS, page cache, accounted owners, scratch and
physical read/write work where they explain a claim.

Measure client latency from scheduled issue through the terminal response,
including client queueing and bounded retry. Use nearest-rank p99 for the
successful logical calls of each producer and window. For sorted `n > 0`
latencies take one-based position `ceil(0.99*n)`. Keep client attempts and
logical calls distinct. Goodput is the number of correct successful logical
calls completed in the declared steady window divided by its elapsed time.
Report offered calls, admitted calls, correct successes, resource refusals,
deadline outcomes, cancellations, and every remaining failure by status. Each
logical call belongs to exactly one terminal outcome, and any still in flight
must be reported at the cutoff. Rejected or timed-out calls cannot increase
goodput or be erased to improve the apparent latency. An incomplete or
undersampled producer has no SLO verdict. Retain per-producer results. If an
aggregate is needed, use the worst required producer p99 and sum goodput only
over concurrent producers with the same measurement window.

Use connected 4,096- and 32,768-Vertex cohorts for the declared GraphOnly
cardinality comparison. Keep the supported offered load and arrival policy,
cache and admission settings, request mix, per-Vertex degree or topology rule,
hardware and time windows matched. Disclose deliberate independent scale
changes such as Edge count. Record hot-set size explicitly and distinguish a
fixed hot set from a full-corpus operating profile. Different offered rates,
declared headroom, signed HA, Receipt and OIDC profiles have independently
scoped evidence and cannot substitute for the matched GraphOnly scale result.
Use the equal-total-budget cache comparison in [Durability](durability.md) for
cache placement or tuning claims. No general throughput target follows from
the 4,096- or 32,768-Vertex qualification cohorts.

## Recovery objectives and measurement

Declare the fault boundary, workload, affected endpoint set, failed member or
volume, target profile, and recovery objective before running the scenario.
Measure routing failover, intact restart and destructive restore independently.
For HA, keep the original admitted configuration through the partition and
verify both the routing view and a normal authorized operation on the serving
node. For restore, include operator verification, selection and restart from
the retained point. Record each recovery phase with one measurement clock and
state which phases the claimed recovery time includes.

Measure observed recovery time from the recorded fault boundary to the first
successful workload probe that meets the declared scope, authority and exact
result. Confirm that success through a declared stabilization window.
Record probe cadence and the last failed probe so the observation has a
defined resolution. Report an unrecovered scenario as such at the measurement
cutoff. Readiness alone does not establish the recovered operation.

Measure acknowledged data loss from an independently retained pre-fault
client ledger. Count acknowledged effects with proven loss and effects with
unverifiable outcomes separately. Record the earliest affected acknowledgement
by Origin or bound client endpoint. Choose workload records or Original
results with a verifiable lifetime and expected outcome through the
observation window. Use exact Receipt status where applicable. Keep
unacknowledged or ambiguous dispatches outside the acknowledged-loss measure
and reconcile them separately. Zero acknowledged loss requires the complete
scoped ledger and a verified matching effect for every recorded acknowledgement.
An older verified recovery point bounds what it can substantiate. A surviving
replica or a newer independently witnessed final point can supply further
evidence. A numeric recovery promise applies only to its qualified scenario.

## Qualification and open evidence

| Requirement | Runtime evidence |
| --- | --- |
| Public wire, capabilities and client behavior | Exercise the normal public listener with each supported protocol/profile and a published-client surface at the candidate source. Verify disabled optional features, unauthenticated and forbidden paths, typed limits and deadlines, and the absence of public private-routine routing. Compare the exact request and identity across an interrupted mutation, status lookup and any authorized retry. |
| Ownership, readiness and drain | Saturate decode, encoding, materialization and stream slots at fixed budgets. Verify protocol-level rejection and cancellation, the delayed release of borrowed credits and reuse after drain. Verify routing withdrawal and direct authorized calls independently during propagation, shutdown, repair and peer changes. |
| Measured bounds | Run the exact assembled candidate with complete windows, terminal counts, configured limits and phase-specific resource measurements. Historical or single-profile runs only qualify their recorded scope. |
| Recovery objectives | Verify normal public operations after signed failover, fresh-process reopen and witnessed restore. Record timing and acknowledged loss against the scoped independent ledger, including cases where no qualified recovery was observed. |

For an expanded operating envelope, fix the workload, durable storage baseline,
source and artifact identities, resource budgets, lifecycle phases and
acceptance limits before measurement. Run at least three fresh matched pairs
for each newly scored point, including both run orders. Verify exact outcomes and Full
reopen. Preflight peak concurrent use on each shared physical volume, including
live and retained generations, staging, Backup, engine workspace and accepted
repair. Maintain the headroom declared for the workload.

Reuse measured evidence only at its original scope. Review applicability to
the candidate and exercise affected paths. Qualify joint workloads with their
concurrent operations and recovery phases present. Physical cold-media claims
require observed physical I/O on a recorded host and device. Apply the same
total memory budget when comparing cache placement.

## Verification

- `Lantern.Service.off_receipt_ledger_keeps_public_capability_disabled` and `Lantern.Service.receipt_disclosure_requires_certified_authorized_runtime` check public Receipt authority independently of the durable ledger.
- `Lantern.Service.admission_preserves_limit`, `Lantern.Service.cancel_retains_charge`, and `Lantern.Service.borrowers_block_release` verify the modeled aggregate budget and ownership release.
- `Lantern.HA.draining_withdraws_routing` verifies readiness withdrawal during drain.
- `Lantern.Service.changed_receipt_continuity_is_status_only`, `Lantern.Service.pending_status_cannot_replace_receipt_continuity`, and `Lantern.Service.cursor_replay_requires_its_binding` verify the client replay boundaries.
- `Lantern.Service.refusals_do_not_increase_goodput`, `Lantern.Service.incomplete_window_cannot_qualify`, `Lantern.Service.latency_and_goodput_do_not_waive_deadline_limit`, and `Lantern.Service.scale_evidence_requires_same_offered_load` verify independent performance evidence rules.
- `Lantern.CapacityFollowup.qualification_requires_fresh_matched_pairs`, `Lantern.CapacityFollowup.reuse_review_cannot_extend_measured_scope` and `Lantern.CapacityFollowup.simultaneous_preflight_preserves_disk_headroom` check measured-envelope evidence, reuse scope and shared-volume headroom.
- `Lantern.CapacityFollowup.added_lantern_cache_at_unchanged_tarp_budget_is_not_equal_total` checks the combined budget when increasing GraphStore cache capacity with the other allowances fixed.
- `Lantern.Service.readiness_alone_cannot_certify_recovery_time`, `Lantern.Service.wrong_scope_cannot_certify_recovery_time` and `Lantern.Service.zero_acknowledged_loss_requires_matching_ledger` verify the conditions for measured recovery.
