# Lantern HA runbook

> This runbook applies the [High availability specification](specification/ha.md).
> See the [replication RFC](replication.md) for protocol details.
> Tracking issue: [#192](https://github.com/anaregdesign/lantern/issues/192).

This runbook tells operators how to run a Lantern cluster in
production: which signals to watch, how to react to partitions, how
to upgrade, and which deployment topologies actually work.

It assumes you have already read the [README](../README.md) quick
start and have at least skimmed §1–§5 of the
[replication RFC](replication.md).

---

## 1. Topology decision matrix

Start here. Pick a row, then jump to the corresponding section.

| Platform | HA (multi-instance) | Single-instance | Section |
|---|---|---|---|
| Kubernetes (StatefulSet + headless Service) | ✅ canonical | ✅ | [§3.1](#31-kubernetes) |
| Docker Compose (explicit signed `lantern-N` origins) | ✅ | ✅ | [§3.2](#32-docker-compose) |
| HashiCorp Nomad + Consul DNS | ✅ user-configured | ✅ | [§3.3](#33-nomad) |
| Plain VMs / bare metal | ✅ signed private origins | ✅ | [§3.4](#34-plain-vms) |

**Why some platforms can't do HA.** Lantern's leaderless P2P needs
(a) stable per-instance addressing for peer discovery and (b)
long-lived inbound gRPC streams between every pair of instances.
Platforms that hide instance addresses behind a load balancer and
recycle instances on the request lifecycle cannot satisfy these, so
use single-instance mode with a persistent volume and public CDC through
`WatchChanges`. See RFC
[D7](replication.md#3-binding-decisions-d1d7).

---

## 2. Replication topology and durability

Both replication topologies store graph and relay records in one node-owned
Tarp database. Enabling receipts adds their records to the same commit.

### 2.1 Single-instance mode (no HA)

No private peer settings means no pump or data-lag gate. No auth settings means
OFF; explicit OIDC still requires original authority provisioning, qualified
native time, current quorum admission and policy. Public CDC uses Role-scoped `WatchChanges`. Raw peer
Subscribe/Snapshot is never mounted on this public listener.

Restart reopens the node’s Tarp volume and resumes its committed Relay position.
Standalone GraphOnly startup can restore a missing volume from a private point.
Peer startup and Receipt restart require an existing database or a witnessed
final Backup restored explicitly. Recover native security state through its
own procedures.

Tarp cleans segments online. Lantern schedules key-ordered compaction after
substantial changes and a quiet interval. The operator command supports
one-node-at-a-time maintenance after bulk imports. See
[compacting the node database](backup.md#compacting-the-node-database).

### 2.2 HA mode (leaderless data replication)

OFF configures the complete independent signed private peer plane explicitly.
OIDC supplies the same human JSON on provision/init/start and derives its planes
from fixed material and current intent. Distinct per-node TLS 1.3/mTLS identities, exact private origins and
homogeneous mode/domain/generation/namespace are mandatory. DNS locates only
approved peers. Renew the signed manifest before expiry (at most ten minutes);
a lost renewal stops serving and peer work after bounded admission expires.
The signed data manifest carries separate lease and cohort revisions. Renewing
an unchanged roster advances the lease only. A topology change advances the
cohort, including removal followed by a return to the earlier roster. The
current data manifest and checkpoint require the signed cohort revision.

The data pump obtains a certified Snapshot and tails each private Subscribe
from the responder-local and per-origin cutoffs described in RFC §9. Data-lag
and search-fingerprint readiness gates remain. OIDC additionally requires the
same original authority profile, qualified native UTC/elapsed intervals and
current quorum admission. Its fixed original voter set has 1–31 members and
requires a strict majority, including for even counts. A replicated sys: image
by itself does not prove current authorization. Quorum or qualified-time loss
stops protected processing under the existing finite bounds even while
application replication is healthy. Neither data discovery nor a surviving
minority can shrink the original voter set.

OIDC `material_root` stores fixed identity keys and historical trust, never
current provider configuration. Every start requires the supplied current JSON;
configured Issuer trust is reconciled before readiness without granting users or
resetting policy. Keep `persistence_root` separate and preserve CLEAN custody.

Follow the [authority contract](security-current-authority.md) for per-origin
custody, immutable operation recovery and intact durable restart. Operational
cutover and final #1610 acceptance remain separate
[#1609 S5](oidc-operations.md#leaderless-s5--remaining-contracts-and-qualification)
exits; local native/Compose conformance does not qualify a production deployment.

### 2.3 Opt-in receipts

`LANTERN_RECEIPT_MODE=graph-only` is the default; it offers no durable
receipt proof. Receipt requires a persistent Tarp directory, deployment epoch
and immutable positive retention, entry and byte limits. Standalone Receipt
requires an explicit stable `LANTERN_NODE_ID` and uses `fresh` for its first
initialization. Native peer Receipt initializes the ledger while stopped and
serves with `restart`; it reads its Origin from the enrolled native state. A
supplied NodeID must match that Origin. Only a fully certified
runtime with bearer authentication advertises `GetReceiptCapability` and
three-state status. Read the responder's capability before using a
receipt-bearing operation. The current [Graph specification](specification/graph.md)
defines the eligible operation families and their exact results. A receipt Add
supplies one explicit nonzero 24-byte `ContribID` per item. Edge Put and prefix
Delete have no receipt contract.
Receipt startup verifies its stored node identity, epoch and policy. A
receipt peer requires the receipt-preserving Snapshot format.

### 2.4 Enroll an empty D4 history

Use the stopped-node `data-author` commands for every native data peer,
including a provisioned one-member OIDC cohort.
Set each node's absolute `LANTERN_DATA_AUTHOR_CUSTODY_FILE` on an independently
owned persistent path outside the Graph, Search and Backup trees. Retain the
entire custody directory, including the checkpoint, its lease and the reserved
`.author-recovery-*` siblings under their existing names. Use the node's
current signed workload configuration throughout. For Receipt, initialize with
the shared durable `restart` configuration and qualified UTC.

1. Run `data-author enrollment` on each stopped workload to read the public identity from its verified roster and local certificate. Review `domain_sha256`, `member_id`, and `public_key`, then pass those values to `data-author init --target PATH --domain-sha256 DIGEST --member-id ID --public-key KEY`. It gives that node a fresh Graph Origin. Run `data-author status --target PATH` to check enrollment and read the initialized Receipt policy fingerprint when applicable.
2. Review one JSON plan with `domain_sha256`, `donor_member_id`, `format` (`graph-only` or `receipt`), the RFC3339 `starts` and `ends` of the coverage interval, and one `authors` entry per signed roster member. Each entry carries hex `member_id`, `origin`, and raw Ed25519 `public_key`. For Receipt, supply a `receipt` object with the 32-hex-character `epoch`, Go-duration `retention`, and integer `max_entries` and `max_bytes`. Lantern computes the fingerprint from these policy values. For GraphOnly, omit `receipt`.
3. On the stopped donor, use `data-author propose-genesis --target PATH --plan PLAN --roster ROSTER` and save its binary output as a new proposal file. On the offline operator host, run `data-author sign-genesis --proposal PROPOSAL --plan PLAN --roster ROSTER --operator-key-file KEY_FILE` and save its binary output as the certificate. For Receipt, also supply `--issuance-directory PATH` pointing to a dedicated existing `0700` directory on the offline operator host. The signer durably records the first Receipt epoch and binds its exact policy and donor proposal before signing. Keep the directory and the operator key outside serving mounts and Graph backup or restore destinations. Use the same directory for every subsequent Receipt rotation in this deployment.
4. While the certificate and workload lease admit activation, run `data-author activate-genesis --target PATH --certificate CERTIFICATE --roster ROSTER` on each stopped node using the same artifacts. An interrupted activation can leave custody in `Selecting` at epoch zero. Repeat `data-author activate-genesis` with the exact artifacts and retain the prepared custody files. Start ordinary serving after the checkpoint reports the matching active epoch.

For an OFF or provisioned OIDC peer, step 4 can run during the first Server start. Set both
`LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE` and
`LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE` to the exact signed artifacts after
stopped Graph initialization and operator signature. The Server uses its one
existing workload time owner to verify and select genesis before adopting
listeners. After an interruption, use the same artifact bytes. If workload
membership already has a selected checkpoint, use its normal `resume` mode.
Once active, standard restarts use the selected native certificate and custody.
Omit both artifact settings after activation and retain the files in operator
custody.

For a new provisioned OIDC Receipt peer, `init-security --data-author` can
perform step 1. Provide an absolute `LANTERN_DATA_DIR` and independent author
custody path and set `LANTERN_RECEIPT_MODE=restart` with the selected epoch and
policy. This initializes the empty ledger using the same qualified workload
owner as control initialization. Read the generated Origin and policy with
`data-author status`, complete steps 2 and 3 with the offline operator, then
pass the signed artifacts to ordinary first startup. The OIDC Server reuses its
own serving control authority's time lease for selection.

Existing or missing history follows the [D4 reconciliation contract](specification/ha.md#cross-publisher-d4-coverage).
The empty-history commands apply to newly enrolled Origins.

### 2.5 Select a nonempty D4 successor

Quiesce new Originals and verify that the intended donor covers every
predecessor's final sequence and HLC. Stop the data authors before issuing
fences. Retain the predecessor certificate and its exact signed roster.
Review a successor plan with the genesis plan's fields plus `previous_epoch`,
`previous_certificate_sha256`, `previous_roster_sha256`, `epoch`, and
`active_roster_sha256`. The epochs and digests refer to the selected predecessor
and the reviewed next roster. Preserve the receiver's independent checkpoint.

1. Use `data-author fence --target PATH --plan PLAN --workload-key-file KEY_FILE` on each stopped predecessor with the same reviewed plan. Keep every binary fence and confirm that the reconciled donor contains each exact author point. For an ordinary Receipt successor, the plan's `receipt` policy must match the stopped nodes' current configuration.
2. On the stopped donor, run `data-author propose-successor --target PATH --plan PLAN --roster ROSTER --artifact ARTIFACT`, supplying `--fence FILE` once per predecessor. The donor writes the artifact to a new path and emits the binary proposal. Use the exact artifact for approval and installation.
3. On the offline operator host, run `data-author sign-successor --plan PLAN --prior-certificate PRIOR_CERTIFICATE --prior-roster PRIOR_ROSTER --roster ROSTER --artifact ARTIFACT --proposal PROPOSAL --operator-key-file KEY_FILE`, again supplying every `--fence FILE`. Save the binary certificate. Keep the signing key in offline custody.
4. Use `data-author install-successor --target PATH --certificate CERTIFICATE --roster ROSTER --artifact ARTIFACT` on each stopped continuing author. The local checkpoint and exact selected native state must agree before restarting the node.
5. To add a new Author to this history, initialize its stopped target with `data-author init` and confirm `phase unenrolled` with `data-author status`. Include its fresh Member, Graph Origin and workload key in the reviewed successor plan and signed active roster. Install the same signed successor and donor artifact using `data-author install-successor --target PATH --certificate CERTIFICATE --roster ROSTER --artifact ARTIFACT --plan PLAN --prior-certificate PRIOR_CERTIFICATE --prior-roster PRIOR_ROSTER`. Use the independently reviewed predecessor certificate and roster from step 3. The new Author must have an empty local native cut and both its Member and Graph Origin must be new to the predecessor cohort.
6. After interruption in `Selecting`, use `data-author resume-successor --target PATH` to retry the exact staged generation or settle an already selected successor. A mismatch or expired interval requires review of the retained cut before bringing the node back into service. Start the node when `data-author status` reports the selected active successor epoch.

#### Rotate the Receipt deployment epoch

Keep the predecessor cohort and its exact active `restart` Receipt settings for
fencing and donor preparation. In the reviewed successor plan, put the exact
predecessor settings in `previous_receipt` and the exact next settings in
`receipt`. Choose a fresh 32-hex-character `epoch` for the next settings,
including for a rotation that keeps the policy unchanged. Review both objects
even when the predecessor has no live Receipts.

1. Before fencing, run `data-author reserve-receipt-epoch --plan PLAN --operator-key-file KEY_FILE --issuance-directory PATH` on the offline operator host. Use the directory retained at Receipt genesis. The reservation consumes the epoch even if the operation is abandoned. Preserve the directory across restarts and Graph restores.
2. Follow steps 1 and 2 above using the predecessor settings. Every predecessor signs its exact frozen native cut and Receipt high-water alongside both policies. Prepare and retain the exact donor artifact emitted for the rotation.
3. Follow step 3 above with `--issuance-directory PATH` and `--verification-scratch-dir SCRATCH`. Use an existing private `0700` scratch directory outside issuance custody. The operator verifies the artifact and its Receipt postings within a shared volume budget, then records the exact proposal before signing. `--verification-scratch-bytes` sets that budget and defaults to the artifact limit plus 128 MiB. If a certificate output is lost, repeat signing with the same plan and donor proposal.
4. Persist the reviewed next `restart` Receipt settings for every continuing node. With those settings, follow step 4 above with `--plan PLAN`. Resume an interrupted selection using the same next settings and retained staged checkpoint. Restart only after custody settles the verified successor.

To transfer the artifact over the private workload plane, first install it
locally on the designated donor and start that donor on the selected successor.
Set `LANTERN_DATA_AUTHOR_SNAPSHOT_ARTIFACT_FILE` to the exact private artifact and
`LANTERN_DATA_AUTHOR_SNAPSHOT_SPOOL_DIR` to a dedicated pre-existing private
`0700` directory on the donor. The donor verifies a sealed copy before it opens
its private listener. The source file and publication spool occupy separate
space. Shared scratch accounting charges the sealed copy and its metadata.
Use `--from-peer` in place of `--artifact` on another stopped receiver with the
active signed workload roster already selected in its membership checkpoint.
The receiver still uses the certificate and roster from step 3, and a fresh
Author still supplies the independently reviewed predecessor inputs in step 5.
Once transfers are complete, omit both publication settings on the donor's
next start to release the publication configuration. Transfer and selection
must fit the original response admission and the signed successor interval.

---

## 3. Per-platform deployment

### 3.1 Kubernetes

The [Helm chart](../deploy/helm/lantern/README.md) defaults to one OFF Server.
OFF HA requires explicit `peerPlane` membership/operator/identity material.
OIDC supplies current per-pod human JSON and fixed identity material; both modes
retain per-pod durable runtime-state PVCs. The private headless Service includes
bootstrapping pods; the public Service remains readiness gated. More than one
replica without signed membership fails rendering/startup.

OIDC requires `auth.configSecret` containing each Pod's complete human JSON and
`auth.existingSecret`/the exact eight-path `auth.files` identity allowlist. Its
trusted init selects only that Pod's private input/material; the Server never
mounts raw cohort Secrets. Supplied JSON uses `material_root` `/run/lantern-security`,
selects the actual Pod name and keeps `persistence_root` at `runtimeState.dir`.
Current public TLS/proxy/provider settings come from JSON; no competing OFF
public-TLS/peer environment recipe is used. Keep each Pod's private keys and
native state exclusive to it.

The input is an immutable per-Pod snapshot, reread on every process start.
Changing the source Secret requires Pod replacement, not container-only restart.
Signed membership copies still expire; the chart adds no automatic Secret-to-
private-file renewal adapter. This known delivery gap and actual Kubernetes
acceptance remain held **0/1** in [#1636](https://github.com/anaregdesign/lantern/issues/1636).
Rendering/source tests do not qualify continuous Kubernetes renewal or resume
held cluster work. See the [chart boundary](../deploy/helm/lantern/README.md#finite-membership-delivery-boundary).

Changing public mode, security generation or
namespace requires a fenced homogeneous migration. No pod-ordinal election is
provided. Protected diagnostics remain on loopback, with local exec probes;
production scraping needs an operator-authenticated sidecar.

### 3.2 Docker Compose

The [canonical Compose stacks](../deploy/compose/README.md) each start three
Servers, Admin, MCP, Prometheus and three separate mTLS metrics relays.
The default file is local OFF; `docker-compose.oidc.yml` selects the maintained
OIDC stack with a verified HTTPS frontend and pinned browser authority.
Both require explicit compatible immutable images and retained private identity,
membership and state. Operator signing custody remains outside Server mounts.
The specialized renewable-membership operator profile is standalone and uses
its own static/renewable/state directory contract; it is not a canonical-stack
overlay. Public OFF does not weaken private membership.

SDK failover remains opt-in over fixed known public endpoints. Dynamic pools
belong to an operator proxy/DNS boundary; clients do not discover membership.
A load-balancing URL does not prove read/stream responder stickiness. Public
CDC resumes only with Server-issued opaque scope-bound checkpoints, and gaps
require revalidation rather than manufactured origin offsets.

### 3.3 Nomad

Provision stable per-instance HTTPS private origins, unique workload URI/SAN/SPKI
identities and independently signed membership. Consul DNS locates these
approved names only. Persist anti-rollback enrollment and sys: state with
exclusive node ownership. Never derive approval from discovered IPs.

### 3.4 Plain VMs

Use the same exact signed private origins and per-node mTLS identity contract.
Omit the peer plane for one instance. Public OIDC clients need verified TLS,
explicit machine/OIDC Roles and current policy; a peer credential is not a
client credential. See [OIDC operations](oidc-operations.md) for renewal,
operator fencing, native restore and quorum availability.

## 4. What to watch (signals)

All metrics are exposed at `/metrics` on the metrics address
(`LANTERN_METRICS_ADDR`, default `:9090`). The names below are the
exact Prometheus series.

### 4.1 Cluster health

| Metric | Type | What it tells you |
|---|---|---|
| `lantern_replication_lag_seq{peer,origin}` | gauge | How many mutation log entries this pod is behind `peer` for that `origin`. **The single most important HA signal.** |
| `lantern_replication_apply_total{op}` | counter | Remote mutations applied locally. Sum the rates across operation types for replication throughput. |
| `lantern_replication_dropped_total{peer,reason}` | counter | Replication frames or peer interactions dropped. `reason` is `self_echo` / `subscribe_failed` / `snapshot_failed` / `dial_failed` / `peerstatus_failed` / `catchup_failed` / `discovery_failed` / `clean` / `ctx_cancel`. A persistent non-zero rate (excluding `self_echo` / `clean`) signals an unreachable or stuck peer. |
| `lantern_anti_entropy_cycles_total` | counter | Anti-entropy ticks. Should advance at `LANTERN_ANTI_ENTROPY_INTERVAL_MS` cadence. |
| `lantern_anti_entropy_gaps_found_total{peer,origin}` | counter | Non-zero = real divergence detected and being repaired. Spiking after a partition heal = expected. Persistently incrementing in steady state = open a bug. |
| `lantern_search_config_match{peer}` | gauge | `1` means the peer's search capability fingerprint exactly matches this pod; `0` means missing/mismatched and keeps readiness `NOT_SERVING`. |
| `lantern_search_config_mismatch_total{peer}` | counter | Pump/anti-entropy observations of missing or mismatched search config. A rising counter means the topology is still heterogeneous. |
| `lantern_mutation_log_entries_total` | counter | Total mutations ever logged on this pod. |
| `lantern_mutation_log_capacity` | gauge | Ring buffer capacity. If sustained `rate(mutation_log_entries) × subscribe_lag_seconds > capacity`, slow peers will fall off and re-snapshot. |
| `lantern_subscribe_active_streams` | gauge | Inbound subscribers (peers + external CDC). Drop = peer disconnect or CDC consumer crash. |
| `lantern_subscribe_dropped_total{reason}` | counter | `reason=gapped` means a peer's `from_seq` fell off the ring buffer (the pump re-snapshots automatically); `reason=send_failed` is a broken outbound stream. |

Peer-labelled series follow the last successfully applied signed roster.
Removing a peer retires its series. An unchanged renewal or a rejected
replacement preserves them. The lag and gap series follow the current graph
Origin reported by each peer. Per-peer counters can restart after rejoining.

### 4.2 Resource / cache health

| Metric | What it tells you |
|---|---|
| `lantern_vertices`, `lantern_edges` | Current **live** working-set size. Must agree (within `lantern_replication_lag_seq`) across peers. These gauges do not include causal barriers. |
| `lantern_causal_metadata_{entries,estimated_bytes,entries_high_water,estimated_bytes_high_water,rejected_total,oldest_retention_deadline_seconds,limit,over_limit}{kind="vertex"|"edge"}` | Complete retained causal-identity budget: live HLC floors, Put barriers, and Delete tombstones counted once per identity. Use this family for admission/capacity alerts. |
| `lantern_vertex_causal_barrier_entries`, `lantern_edge_causal_barrier_entries` | Accepted-expired or otherwise non-visible live Put floors retained to fence delayed older writes. They do not fall merely because TTL GC runs. |
| `lantern_ttl_expirations_total{kind}` | TTL-driven evictions. |
| `lantern_gc_duration_seconds` | GC sweep latency histogram. |
| `lantern_build_info{version,commit,go_version}` | Version pinning for cross-checks during upgrade. |

Reads hide expired values at their deadlines. Online TTL GC scans committed
Tarp snapshots in pages of up to 128 rows and 1 MiB of encoded input, with
one larger valid row allowed to make progress. It rechecks each batch on the
current write cut. Foreground writes can proceed between batches, and a
renewal committed before reclamation survives. An expired Edge can continue
to count against physical capacity until the sweep removes its last Source
and header. Zero-weight and dangling Edge cleanup still removes a whole
bucket atomically. GC duration measures the whole sweep, including discovery
and writer waits. It can increase even when the individual publication gate
holds get shorter.

### 4.3 Search health and replica consistency

Search has both a local derived index and a cluster-wide configuration
contract. Check both before attributing a search incident to ordinary RPC
latency:

**Do not serve mixed search configuration.** Every search-affecting setting
must produce the same `GetServerStatus.search.config_fingerprint` on every
member. A mismatch correctly keeps readiness `NOT_SERVING` while replication
continues. Search reads remain local/eventual, and BM25 scores are relative to
the local corpus; do not compare scores across lagging replicas or unrelated
queries. The [canonical SearchVertices contract](search.md) defines projection,
typed errors, TTL consistency, cursor affinity, and failover behavior.

| Metric | What it tells you |
|---|---|
| `lantern_search_index_state{state}` | One-hot local state. `healthy=1` serves searches; `incomplete=1` rejects them until a bounded rebuild succeeds; `disabled=1` is intentional only when Search is disabled. |
| `lantern_search_index_retained_ratio` | Estimated retained/live byte amplification. Sustained growth indicates compaction pressure even when logical counts look stable. |
| `lantern_search_index_{docs,physical_documents,expired_documents}` | Logical vs physical retention. A widening physical/live gap with expired documents points to purge/GC lag. |
| `lantern_search_index_expiration_queue_entries` / `_expiration_purged` | Expiration backlog and forward purge progress. |
| `lantern_search_index_rebuild_count` / `_last_rebuild_duration_seconds` | Whether recovery rebuilt the index and how expensive the latest rebuild was. |
| `lantern_search_config_match{peer}` | Per-peer fingerprint agreement. Any 0 keeps replicated readiness degraded. |
| `lantern_search_calls_total{mode,outcome,reason}` | Exactly one terminal observation per Search RPC; use it for outcome/error ratios. |
| `lantern_search_phase_duration_seconds{phase,mode}` / `lantern_search_work{kind,mode}` | Splits slow searches into analysis, expansion, postings/positions, and candidate selection. |

The Admin Ops Search card shows the current replica's capability and index
snapshot. Its Search metrics group defaults to per-replica series, including
p50/p99 outcomes and index/config health, so one unhealthy pod is not averaged
away.

### 4.4 RPC layer

The in-house Connect interceptor in
`server/provider/connect_middleware.go` exposes the canonical
`grpc_server_*` metric names (started / handled / handling time).
The names are intentionally retained for operator-dashboard continuity
after the gRPC middleware was deleted in #337/#352; the wire protocol is
Connect. Use them for per-RPC latency SLOs.

### 4.5 Alerts worth shipping (PromQL sketches)

```promql
# Pod has been lagging a peer for > 60s
max_over_time(lantern_replication_lag_seq[1m]) > 1000

# Mutations being dropped persistently (not just at startup)
rate(lantern_replication_dropped_total[5m]) > 0

# Anti-entropy cycles stalled
rate(lantern_anti_entropy_cycles_total[5m]) == 0

# Replica count != desired (paired with the chart's PDB minAvailable)
count(up{job="lantern"} == 1) < 2

# A peer disappeared from /metrics altogether
absent(lantern_replication_lag_seq{peer="…"})

# A local Search index cannot safely serve
max by (instance) (
  lantern_search_index_state{state="incomplete"}
) == 1

# Search retained storage is more than 2x live for 15 minutes
min_over_time(lantern_search_index_retained_ratio[15m]) > 2

# Any observed peer has a different Search configuration
min by (instance) (lantern_search_config_match) == 0

# Search internal/deadline terminal failures are occurring
sum by (instance) (
  rate(lantern_search_calls_total{outcome=~"internal|deadline_exceeded"}[5m])
) > 0
```

Tune thresholds to your write rate; the qualitative shape — lag and
dropped should be ~0, anti-entropy ticks should be non-zero — is the
load-bearing part.

One traversal-specific signal: with `LANTERN_TRAVERSAL_TIMEOUT_MS` set
(#842), an `Illuminate` returning `DEADLINE_EXCEEDED` means the SERVER's
traversal budget expired — an expensive PPR / deep BFS was cut to protect
writers and the GC tick — not a network problem. Raise the budget or narrow
the request (smaller k/step, larger epsilon) rather than retrying as-is.

---

## 5. Capacity planning

Every replica stores the complete graph, retained relay and optional receipts on
its own Tarp volume. Size each node for its live data and history plus temporary
space for generation installs and compaction. Provision space separately for
private backups and the graph-only Snapshot spool. A recovering peer transfers
a retained suffix when available, or a Snapshot and tail when history has
expired.

Measure peak RSS with representative data, queries, writes, catch-up and backup
on one replica. Include the resident graph metadata, optional search index,
Tarp caches and temporary allocations when setting the pod memory limit.
The [storage guide](backup.md#compacting-the-node-database) describes disk
headroom for physical maintenance.

`LANTERN_ANTI_ENTROPY_INTERVAL_MS` controls the reconciliation cadence
(default 30 seconds). `LANTERN_MAX_REPLICATION_LAG` is the readiness threshold
(default 10,000 entries). Choose the threshold using the write rate and the
lag your application tolerates during catch-up.

**Saturation guard (`LANTERN_MAX_VERTICES` / `LANTERN_MAX_EDGES`, #848):**

A kernel OOM kill interrupts serving and requires the node to reopen its Tarp
volume and catch up with peers. Set admission limits for the retained
indexes and working data so that an oversized batch fails before an OOM.

- Set both caps from the sizing estimate above: divide the memory budget
  allocated to graph data by measured per-entry heap cost and leave slack for
  concurrent in-flight batches. Each cap conservatively counts live identities
  plus matching Put barriers; an additive edge that coexists with a barrier can
  be counted twice. The complete retained-floor union uses the separate causal
  budgets below.
- The caps are enforced at the **local write-RPC boundary only**. At
  capacity, `PutVertices` / `AddEdges` / `PutEdges` return
  `RESOURCE_EXHAUSTED` naming the knob; reads, deletes, replication apply
  and backup restore always proceed (rejecting writes peers already
  committed would break convergence). Replication/restore may therefore take
  a replica above its configured admission cap; treat it as a soft local
  guard, not a cluster-wide hard heap limit.
- There is **no eviction policy**: a rejected writer must wait for TTL
  decay, GC, or deletes to free capacity, then retry. This is decay-first
  by design.
- For non-zero legacy caps, alert on
  `(lantern_vertices + lantern_vertex_causal_barrier_entries) /
  scalar(lantern_capacity_limit{kind="vertex"}) > 0.8` and use the matching
  edge gauges. `lantern_validation_rejected_total{reason="capacity"}` counts
  these conservative admission rejects.
- Keep `GOMEMLIMIT` below `resources.limits.memory` as the second line of
  defense — the caps bound entry counts, not bytes. The Helm chart defaults
  `runtime.goMemoryLimit` to `384MiB` under its `512Mi` container limit so a
  restore plus replication catch-up triggers Go GC before a kernel OOM kill.
  The Kubernetes memory request remains unchanged. Override both values
  together and retain headroom for stacks and non-Go memory.

**Causal metadata guard (`LANTERN_MAX_VERTEX_CAUSAL_ENTRIES` /
`LANTERN_MAX_EDGE_CAUSAL_ENTRIES`, #1204):**

- Size these separately for the union of live Put HLC floors, accepted-expired
  Put barriers, and D4 Delete tombstones. One identity consumes one slot even
  while its representation changes; a Delete preserves the resurrection floor
  without double-charging the transition.
- A local Put/Delete needing a new slot fails atomically with
  `RESOURCE_EXHAUSTED`. Replacing an existing identity is allowed. Replication
  apply and backup restore bypass local causal admission. Non-zero-HLC
  replicated state remains visible in current/high-water and `over_limit`;
  zero-HLC backup restore creates no causal floor and affects live/legacy
  capacity instead.
- Alert before a **non-zero** configured limit using
  `(lantern_causal_metadata_entries / lantern_causal_metadata_limit)
  and on(kind) (lantern_causal_metadata_limit > 0)` (filter to `vertex` or
  `edge` as needed). A zero limit means unlimited and must never form a ratio
  alert. Pair the logical
  estimated-byte gauge with Go heap metrics; it is stable accounting, not an
  allocator measurement. Watch `rejected_total`, `over_limit`, and the oldest
  tombstone deadline when deciding whether to raise the budget or shorten D4.
- An exact equal/newer Delete transitions a barrier-only identity into a
  bounded tombstone but does not free its causal slot until D4 expiry or a
  newer write supersedes it. It does free the legacy live/barrier-cap slot.
  Prefix Delete cannot find barrier-only identities.

**Securing the cluster (#1599/#1608)**

No auth settings means public OFF. Explicit OIDC requires administrator Issuer
and subjects, complete current native sys: authority and secure transport.
Permissions come only through Roles, with literal prefix Deny precedence.
Reflection requires schema permission; machine export requires explicit
export/read Roles. Recent interactive authentication is required for security
changes, not ordinary machine export.

Every HA member, including OFF, uses the independent signed private peer plane.

On Linux amd64/arm64 and Darwin arm64, private OFF also owns a qualified native
workload-time clock; OIDC borrows its existing authority clock. Declare the
read-only `/etc/ntp.conf` input with the existing exact source
`server time.asia.apple.com`. Missing/invalid input refuses without scalar
fallback. Existing other-target OFF/native TLS remains supported with its
strict scalar-rollback guard and limitation. Standalone OFF needs no source.
This source file does not change the host clock or OS time-service settings.
Native/source premises, whole-interval membership and certificate validity,
original non-extendable 30s private RPC budgets and durable floors still apply.
Ordinary source loss may use sound widening holdover and existing reacquisition;
DENY, native terminal faults and latched Store faults retain their distinct
refusal rules. A successful later sample/reload cannot reset a permanent latch.

Retired static bearer and public peer settings fail startup, even when empty.
Do not roll a mixed OFF/OIDC domain, share peer keys or use a public token for
private synchronization. The [operations guide](oidc-operations.md) is the
configuration, renewal, browser, diagnostics and fencing contract.

## 6. Partition behaviour & split-brain

Lantern acknowledges local durable writes and replicates asynchronously.
A partitioned node can serve while its local graph, workload and applicable
authority admit the operation. Route traffic only to ready replicas. A node
can lose readiness from lag or Search configuration mismatch, and serving
can stop when workload, trusted time or OIDC authority expires.
See the [High availability specification](specification/ha.md#routing-and-partition-behavior).

`SearchVertices` uses the answering node's admitted cut. Document membership,
BM25 statistics, scores, and top-k order
can differ until heal. Static SDK failover may therefore change a search
response. Route user traffic only to ready replicas and wait for lag plus
search-config signals to converge before comparing exact results.

Search pagination is intentionally endpoint-sticky. The first page may land on
any ready replica, but every non-empty search cursor must return to that same
process: sessions and signing keys are neither replicated nor portable. Enable
load-balancer affinity for at least the advertised
`GetServerStatus.search.cursor_ttl_seconds`; static Go SDK failover pins a
continuation to its current endpoint. If that endpoint is lost, the client gets
typed `SEARCH_CURSOR_INVALID` or `SEARCH_CURSOR_STALE` and must restart from
page one—never resume the cursor on another replica. Tune the session count,
hit, and aggregate-byte caps together with replica memory, and alert on clients
that repeatedly restart deep page chains.

One-page failover is also a new local/eventual read, not continuation of the
lost replica's snapshot. Its membership and numeric scores may legitimately
differ until graph state and `config_fingerprint` converge.

Accepted Put batches replicate as one authoritative mutation containing
ordered `ReplicatedPutVertices` or `ReplicatedPutEdges` entries. Live outcomes
and causal barriers keep their original accepted order, including duplicate
identities; receivers must not regroup them or re-decide an accepted-expired
outcome from their local wall clock.

| Mutation type | Partition-time behaviour | Post-heal |
|---|---|---|
| Add-only `AddEdge*` history | Both sides accumulate contributions. | G-Set union: every contribution survives. Weight = sum. |
| Put-only `PutVertex*` / `PutEdge*` history | Both sides accept an authoritative live or causal-barrier outcome. | Higher HLC wins (LWW); same HLC → higher origin ID wins. Losing outcome is silently superseded. |
| Put/Delete LWW history | Both sides accept. | Higher-HLC value, barrier, or tombstone wins while D4 is retained. **Resurrection hazard if partition > `tombstone_ttl`**. |
| Mixed `PutEdge`/`AddEdge` or `DeleteEdge`/`AddEdge` | Both sides accept. | The greatest reset floor wins; only Add contributions with later HLCs survive. Weight is summed in canonical `(HLC, ContribID)` order after heal. Delete still needs D4 retention. |

Snapshot bootstrap preserves each Add's original HLC along with its ContribID.
Put barriers and Delete tombstones arrive before live edge rows, so the same
reset floor applies after bootstrap and during Subscribe-tail replay.
Active Delete tombstones also cross Snapshot with their original absolute D4
deadline, before live graph frames. A newly bootstrapped peer therefore rejects
pre-cutoff older Put/Add mutations that arrive from another peer during D4;
Snapshot replay does not renew the Delete window.

**Known convergence boundary:** a partition that exceeds the D4 tombstone
horizon. A `Delete` on side A may be reaped before side B learns about it,
after which side B's stale Put can resurrect the identity. Mitigations, in
order of preference:

1. Detect partitions early (alert on `lantern_replication_lag_seq`
   spiking and `lantern_anti_entropy_gaps_found_total` going non-zero
   on **both** sides of the alleged partition).
2. Keep partitions short. If you can't, extend D4
   (`LANTERN_TOMBSTONE_TTL` — see RFC §4 for the constraint
   that no live TTL may exceed tombstone TTL).
3. After a long partition heals, [force re-snapshot](#9-recovery-procedures)
   from the side you trust.

Keep the receipt peer’s Tarp volume attached during repair. The peer
requires an exact `RECEIPT` cut.

If mixed edge weights differ after lag reaches zero, inspect whether a Delete
floor expired during a long partition. Quiesce that identity and force a
snapshot from the authoritative replica if it did.

For receipt-bearing writes, a matching same-endpoint retry within the
admission horizon returns the original result even after the graph changes.
`NOT_YET_OBSERVED` on a lagging peer is not proof of non-execution; poll
status rather than retrying a mutation on that peer. A changed endpoint or
generation permits status lookup only. `NO_LONGER_PROVABLE` is an unknown
outcome, never false, zero, or success.

There is no "split-brain detector"; the RFC is explicit that
partitions are healed by anti-entropy ([RFC §§6, 10](replication.md)).
If you suspect divergence after a long event, compare
`lantern_vertices` / `lantern_edges` and the two causal-barrier gauges across
pods after lag reaches zero. Equal cardinalities are necessary but not proof of
equal contents; use anti-entropy signals and application-level spot checks
before declaring recovery complete.

---

## 7. Rolling upgrade procedure

**Compatibility exception for the absolute Delete deadline wire field.**
The `Mutation.tombstone_expiration` transition cannot use the normal rolling
procedure below. An older follower ignores the new field and renews D4 from
its own clock; a newer follower rejects a retained older Delete missing the
field. Keep old and new versions out of the same replication membership,
including during bootstrap and Subscribe catch-up. Pausing new Deletes alone
does not remove older Delete entries from retained logs. Deploy a fresh,
homogeneous upgraded cohort, or prepare and verify a separate migration of an
existing cluster before changing its peer set. No mixed-version migration is
qualified by this release.

That graph-only Delete-field exception is **not** a receipt-format migration
path. Private receipt storage, Snapshot and backup formats have one
current shape each; old versions and mixed receipt peers fail closed, with no
V1 downgrade, dual reader, or conversion during a rolling update.

The chart uses `RollingUpdate` with `podManagementPolicy: Parallel`
for boot, but one-at-a-time for upgrades. Manual steps for non-Helm
deploys:

1. **Pre-flight:** verify all peers are in sync.
   `max(lantern_replication_lag_seq) == 0` across the cluster.
2. **Drain one pod:** stop or evict it. Set the PDB to the required serving minimum for this cohort
   (for example `minAvailable: 2` with three replicas); its chart default is 1.
3. **Restart with a compatible image on the same volume.** Both modes reopen the
   committed Tarp generation and resume from the retained origin frontiers.
   A gap beyond peer replay history requires a Snapshot and tail in the node's
   negotiated format. Receipt mode requires a `RECEIPT` Snapshot.
4. **Wait for `/readyz` = 200** on the new pod. Allow for data catch-up, current signed membership and policy
   acquisition. An OIDC authority restart also waits for the full 35s clock
   fence; elapsed time alone does not establish readiness. If the pod remains
   unavailable, see [§9.3](#93-pod-stuck-not_serving-after-restart).
5. **Confirm convergence:** `lantern_replication_lag_seq{peer=*} == 0`
   for the new pod. `lantern_build_info{version=…}` reflects the new
   tag.
6. Move to the next pod.

**Never** upgrade the whole cluster simultaneously. There's nothing
in the protocol that *strictly* requires sequencing — but the PDB and
the readiness gate are what make this safe; bypass them and you've
created an unnecessary availability dip.

### 7.1 Zero-drop drain (no client-visible request errors) (#768)

The procedure above keeps the *cluster* available, but a rotating pod
can still drop **in-flight / freshly-routed** client requests in the
window between `SIGTERM` and the moment kube-proxy / the load balancer
removes the pod's endpoint. The graceful-drain knobs close that window:

- **`LANTERN_DRAIN_DELAY_SECONDS`** (server-side, the primary mechanism;
  Helm `drain.delaySeconds`, Compose env, default 5). On `SIGTERM` the
  server flips the overall `""` gRPC health entry and `/readyz` to
  `NOT_SERVING` **immediately** (so probes/LBs deregister it) but keeps
  the listener **serving** for this long, so requests routed during the
  propagation window still succeed. It needs no shell in the image — the
  drain is internal. Set it slightly above your platform's
  endpoint-propagation lag (k8s: typically 1–5 s).
- **`terminationGracePeriodSeconds`** (Helm `terminationGracePeriodSeconds`,
  default 45; Compose `stop_grace_period: 45s`). Must be **≥
  `drain.delaySeconds` + `LANTERN_SHUTDOWN_TIMEOUT_SECONDS`** (default 30)
  so the drain window *and* the in-flight flush both finish before
  `SIGKILL`. The old hard-coded 30 s left no headroom.
- **`minReadySeconds`** (Helm, default 10). A freshly-restarted pod must
  stay Ready this long before the controller disrupts the next one, so a
  pod whose readiness flaps right after restart doesn't cascade.
- **`drain.preStop`** (Helm, default **off**). An optional `sleep`
  preStop hook for meshes that drain on container lifecycle rather than
  readiness. Usually unnecessary because the server-side hold already
  covers the propagation window; it requires `/bin/sleep` (present on the
  alpine server image, absent on distroless).

**Verify** a zero-drop rollout by driving steady SDK load across a
`kubectl rollout restart statefulset/<release>` (or a Compose
recreate-one-at-a-time loop) and confirming no `Unavailable` /
connection-reset errors, and that `/readyz` returns **503 at the start
of termination** before the listener stops accepting.

**Single-instance** deploys (`replicaCount: 1`) have no peer to fail over
to, so the drain still flips `/readyz` (the platform shifts traffic to the
new instance). Reattach the same Tarp volume to retain the graph, relay positions and any enabled receipts across rotation. Recovery after volume loss is described in [backup.md](backup.md).

**Wire compatibility.** The graph-only Delete deadline exception above
applies to its own wire transition, not to receipt formats. A parseable new
field can still change replication semantics; test a homogeneous cohort
before any rollout. No obsolete receipt compatibility path is supported.

---

## 8. Scaling up / down

### 8.1 Scale up (add a pod)

Provision a unique workload identity, public/private certificate pair and fresh
owned enrollment state. Publish a newer signed manifest authorizing its exact
private origin before starting the node; distribute it to all members within
the expiry budget. Snapshot/Subscribe catches up application data. OIDC also
requires current security revision and lease before public readiness.
Kubernetes replica count or a DNS record alone does not authorize this node.

### 8.2 Scale down (remove a pod)

Drain public traffic, publish and distribute signed membership revocation, then
stop the workload and retire its identity/state according to operator policy.
Existing admissions expire within their bounds. A disappearing DNS record alone
is not revocation evidence. Preserve PDB and surviving current-policy capacity.
Retain the per-node Tarp volumes while scaling to zero. Receipt and native
security recovery each require their original continuity evidence. See §9.4 and [OIDC operations](oidc-operations.md).

## 9. Recovery procedures

### 9.1 Recover a gap after a partition

When anti-entropy repeatedly reports a gap, compare the committed origin
frontiers and retained history on the affected node and its healthy peers.
Pump and anti-entropy request a Snapshot when the donor reports
`RETAINED_HISTORY_MISSING`. An enrolled receiver verifies the donor's signed
counted Snapshot and reserved same-responder tail under its current D4
certificate. Receipt mode additionally verifies its `RECEIPT` baseline and
preserves the Receipt epoch as the local endpoint generation rotates.
Inspect the signed peer configuration, Snapshot staging capacity and install
errors if recovery stalls. Expired or changed D4 coverage requires the
[stopped all-author workflow](#25-select-a-nonempty-d4-successor).

If startup encounters a pending same-epoch recovery, it settles only the exact
selected native candidate against the independent custody witness and current
workload membership. Preserve the native directory and independent checkpoint
if the receiver remains fenced. For a lost or damaged volume, use the
[private recovery procedure](backup.md#private-recovery-for-tarp-storage).

### 9.2 Subscribe ring buffer overflow

When `lantern_subscribe_dropped_total{reason="gapped"}` increments, a closed
subscriber reconnects from the receiver's committed per-Origin cursor. A
donor that proves the required prefix was evicted returns
`RETAINED_HISTORY_MISSING`. The pump then logs `transition="snapshot_start"`
with `reason="gapped"`. After verified selection, it claims the exact
reserved tail. A lost reservation requires a fresh catch-up attempt from
the new selected cut.

Graph-only repair first stages the complete source stream in a private disk
spool, including its EOF and final status, before opening the live install gate.
A failed stage preserves an
existing healthy generation and its tokens; an existing repair fault remains
closed. Only the later live install invalidates the receiver's old generation
and locally owned tokens. Pump and anti-entropy share one installer, so a
competing install is rejected before changing serving state. Staging retains
the original native admission and deadline without extending either.

OFF graph-only HA startup requires an explicit spool directory, total disk budget
and frame limit. The directory must already exist with mode 0700 and be owned
by the server identity. Supply its canonical resolved absolute path; symlink
components are rejected. Each attempt takes its dedicated owner lease. Supply
separate writable staging capacity when running with a read-only root filesystem.
Set the spool directory explicitly on a private volume.
An unconfigured single-node server can start, but Snapshot installation fails
before receiving source data.

Before the first peer-mode GraphOnly start, follow the
[stopped enrollment procedure](#24-enroll-an-empty-d4-history) against the
configured Graph directory. Use the storage owner's identity and the same
Graph budgets as the Server. Ordinary starts reopen the native directory and
its independent author checkpoint. See the
[private recovery procedure](backup.md) for destructive loss.

OIDC graph-only derives `persistence_root/<node>/snapshot-spool` and validates
its retained finite disk/frame profile from the node identity material. Native
initialization creates this private leaf within that node's exclusive writable
state mount; ordinary startup retains it and its owner lease. With
`persistence_root=/state`, the active path is `/state/<node>/snapshot-spool`,
not `/var/lib/lantern-snapshot-spool`. Current human JSON remains required, and
separate `LANTERN_GRAPH_SNAPSHOT_SPOOL_*` variables are rejected by presence.
OIDC receipt mode validates the retained metadata but has no active graph
spool. Receipt-mode collection is unchanged.

The local native fixture explicitly chooses a 128 MiB staging budget and a
32 MiB frame limit. The following illustrates those fixture values with a
placeholder path for OFF; OFF operator deployments choose their explicit capacity:

```sh
LANTERN_GRAPH_SNAPSHOT_SPOOL_DIR=/path/to/private-snapshot-spool
LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_DISK_BYTES=134217728
LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_FRAME_BYTES=33554432
```

Size the disk budget for the complete frame spool, identity indexes, sort/merge
files and charged metadata, rather than source protobuf bytes alone. Logical
extents round up to 4096 bytes and every file, including the stable owner, costs
another 4096 bytes. The quota is shared by that installer and all its staging
files. Sorting retains at most 1 MiB of run records, uses binary merge and allows
at most 128 staging file slots plus the stable owner lease.
Frame size must be positive and no larger than the disk allowance; the disk
allowance must fit the signed 64-bit file offset range. Images larger than the
former 64 MiB limit can be staged when their complete work fits these configured
bounds; an unlimited graph does not imply unlimited Snapshot capacity. Logical
quota exhaustion during collection, or a filesystem error during collection or
detached validation such as ENOSPC, rejects before Begin and releases the
attempt's owned staging data. Leave filesystem
headroom beyond the logical quota and allow for decoded frames, their
contribution rows/per-frame maps, normal graph storage and the independent
responder tail-reservation budget. These bounds
are not a whole-process heap guarantee and do not by themselves qualify
configured-source behavior or sustained-load convergence.

Collection and detached validation leave an existing healthy node serving.
Managed Snapshot installation builds and checks a hidden generation. It
selects Graph, Origin, Relay and applicable Receipt state together. For an
enrolled Author, the selector preserves its exact local Origin and Original
evidence, verifies the original response admission again and synchronizes a
separate custody reservation with both possible settlement checkpoints on the
custody filesystem. A refusal before native selection preserves the
prior cut. An uncertain outcome keeps the affected runtime fenced for exact
reopen. The installer releases payload and index files before verified finish
reopens serving.

On Linux/Darwin, active data files are unlinked before writing; process exit
releases their storage and flock. The next owner may reclaim only exact reserved
empty creation-window slots with matching private ownership/mode/single-link
identity. Unknown or nonempty artifacts are preserved and cause refusal. The
stable empty `.lantern-snapshot-owner` lease file remains; do not delete it while
an owner may be active. The directory is exclusive to this staging role.

The canonical OFF Compose stack requires separate precreated host-owned spool
directories at `/var/lib/lantern-snapshot-spool`, with the configured non-root
owner and mode 0700. It already declares both byte limits; no extra HA or spool
overlay is needed. The
[benchmark overlay](../testbed/bench/compose.graph-snapshot.yml) instead uses
`nocopy: true` and its existing network-free initializer to prepare only the
fresh project's three new staging volumes for the driver's explicit UID/GID.
Receipt profiles and every OIDC profile omit these generic staging overlays.
OIDC graph-only already has its derived private leaf in the node-exclusive state
mount; adding a `/var/lib` staging mount would not configure or isolate that
active path.

The OFF custom-UID membership profile uses the separate
[staging bind overlay](../deploy/compose/docker-compose.graph-snapshot.membership.yml)
after the standalone `docker-compose.membership.yml` operator profile.
Operators prepare new `node-i/snapshot-spool` directories with the exact
workload UID/GID and mode 0700; missing directories are refused without automatic
creation or a production initializer. Each profile requires the explicit
container path and both byte limits in its per-node graph-only configuration.
See the [Compose instructions](../deploy/compose/README.md).

Keep the dedicated staging volume through ordinary restart and preserve its
stable owner file. Fresh benchmark teardown removes only its named project's
volumes; operator bind directories have their own explicit storage lifecycle.
The OFF overlays never reuse existing runtime, state, backup or PVC storage.
OIDC instead retains the initialized dedicated spool leaf within its own native
state mount, which no sibling node may write. Rendered Compose
checks establish configuration shape; ownership, copy-up and flock on the
chosen image/volume driver require their separate runtime proof. These local
checks do not qualify configured-source behavior or sustained-load convergence.

An edge-only working set is valid Snapshot input: endpoint vertices created
implicitly by `PutEdge*` / `AddEdge*` are carried as concrete nil-valued
Vertex frames. A peer repeatedly logging `snapshot_failed` with
`snapshot: nil vertex payload` is therefore not normal gap pressure; it means
the responder is an incompatible pre-fix build or the stream is corrupt.
Finish the rolling upgrade (or remove the incompatible responder) before
increasing the log capacity.

If overflow is **chronic**, write rate has outgrown
`mutation_log_capacity`. Bump
`LANTERN_MUTATION_LOG_CAPACITY` or add cluster capacity.

A different gap occurs when a relay receives an origin's future seq before
its missing prefix. That mutation stays out of reads, `Subscribe`, and the
Snapshot cutoff until the prefix commits. If the pending queue exceeds its
bounded count, byte, or seq-distance limit, the pump logs
`replication: pending mutation buffer full` or `seq gap exceeds` and retries;
it does not publish a higher cutoff over the hole. Check the source's
`PeerStatus` for the missing origin. If the gap persists, restart the affected
replica with its existing Tarp volume and check whether a healthy peer can supply the missing suffix or Snapshot.

Tarp commits an accepted graph change and its relay position together. A
definite rejection leaves the prior committed cut in place. An indeterminate
commit fences the affected runtime. Reopen its data directory, verify the
recovered position, and let the peer pump request the missing suffix or
Snapshot. Check the original operation’s status before retrying a receipt
mutation.

### 9.3 Pod stuck `NOT_SERVING` after restart

Check the rejected native mode/configuration, exact owned durable state,
per-node certificates and signed membership expiry/revision/domain first.
Confirm the writer is fenced/current, the initial 35-second barrier completed
and the replica has a current policy lease. Check actual private port/origin,
CA/SAN/SPKI and DNS resolution; never relax verification to diagnose a failure.
Then inspect data lag and search configuration/index readiness. Probes use the
loopback diagnostics listener; protected production collection needs its own
authenticated boundary. Preserve content-free errors and private raw evidence.

### 9.4 Total-cluster loss

Restart surviving nodes with their own existing Tarp volumes, node identities and
configured Receipt epochs. Continued use of a replicated Origin or Receipt
epoch after destructive loss requires a final backup taken after traffic and
incoming replication stopped. Recover that point explicitly using the
independently retained NodeID and cut SHA-256. Start recovered Receipt nodes
in `restart` mode. A previous scheduled backup can omit acknowledged
operations. If the final cut is unknown, keep the old Origin and epoch
offline. Explicitly initialize a new Origin and reconcile it against
authoritative data before routing to it. Restore native authority and
membership separately.
See the [private recovery procedure](backup.md).

---

## 10. Common misconfigurations (gotchas)

A short checklist to walk before opening an incident:

- [ ] **Incomplete native peer plane:** private/public listeners have distinct
      ports and approved exact origins; every member has its own mTLS identity.
- [ ] **Expired/stale membership or current quorum:** check original cohort,
      renewal/distribution, full authority profile and native time. Namespace isolation alone
      does not prove policy freshness.
- [ ] **Retired static-auth/discovery config:** remove it and provision native
      Roles/signed membership. Empty retired settings are not valid OFF config.
- [ ] **Wrong probes or scraping boundary:** health/readiness is loopback;
      public Health Check is auth-exempt and reports current serving status.
- [ ] **Bootstrapping names unavailable:** the private headless Service must
      publish not-ready addresses while the public Service stays readiness gated.
- [ ] **Tombstone TTL < live TTL:** RFC §4 / D4 — any `Put*` whose
      TTL would exceed `tombstone_ttl` is **rejected** with
      `InvalidArgument`. Either lower the live TTL or raise the
      tombstone TTL.
- [ ] **Durable mode assumed from backups alone.** `graph-only` remains the
      default. `fresh`/`restart` require stable explicit NodeID, data volume,
      epoch, positive immutable receipt limits/retention, and full startup
      certification. Without bearer auth, public capability remains disabled
      even when the private durable runtime starts.
- [ ] **Graph-only Snapshot or obsolete receipt artifact used as repair.**
      A receipt-required peer must negotiate `RECEIPT`; unknown/zero and
      graph-only formats and unsupported private backup shapes fail
      closed. Do not remove artifacts or select an older backup to bypass
      the refusal.
- [ ] **Scaling a single-instance deploy to > 1 replica expecting HA.**
      On a platform that hides per-instance addresses it won't form a
      cluster, and there's no warning. See [§2.1](#21-single-instance-mode-no-ha).
- [ ] **NTP drift > 500 ms.** RFC D3. Watch
      `lantern_hlc_skew_clamped_total` if/when present, or just keep
      NTP healthy.
- [ ] **Heterogeneous search configuration.** Keep every `LANTERN_SEARCH_*`
      value identical across replicas. Pump and anti-entropy compare
      `PeerStatus.search_config_fingerprint` automatically; a mismatch sets
      `lantern_search_config_match{peer}=0`, increments
      `lantern_search_config_mismatch_total{peer}`, logs both fingerprints,
      and keeps readiness `NOT_SERVING` while graph replication continues.
      `GetServerStatus.search.config_fingerprint` remains the direct per-pod
      diagnostic. In particular, a replica with
      `LANTERN_SEARCH_POSITIONS=false` rejects `phrase=true` with
      `SEARCH_POSITIONS_DISABLED` while a positions-enabled replica executes
      the phrase query.
      See the [canonical search HA contract](search.md#replication-failover-and-cursors)
      before changing routing, cursor affinity, or any search setting.

---

## 11. Failure mode reference

Mirrors RFC §[11](replication.md#11-failure-modes), annotated with
operator actions.

| Failure | Signal | What to do |
|---|---|---|
| Single pod crash | k8s probe / Compose healthcheck flips | Reattach the node’s Tarp volume. The node resumes its own relay position and requests its configured peer Snapshot format if gapped. Diagnose crashloops; never silently change epoch. |
| Pod falls behind buffer | `subscribe_dropped_total{reason="gapped"}` increments | Pump auto re-snapshots; durable mode requires `RECEIPT`. Chronic = bump capacity. |
| All peers unreachable on boot | Pod `NOT_SERVING`, no `replication_applied` increments | Check discovery env (§9.3). |
| Total-cluster loss | Every pod down | Recover each node’s current Tarp volume or explicitly restore a verified final receipt cut ([§9.4](#94-total-cluster-loss)). |
| Ambiguous storage commit / runtime uncertified | Startup refuses the listener, or committed graph/status reads fail after an indeterminate Tarp commit | Repair storage or restore a verifiable exact cut. Do not infer non-execution from `NOT_YET_OBSERVED`, restart in `fresh` under the old epoch, or retry on a different endpoint. Disabled capability alone may instead mean graph-only mode or missing auth. |
| NTP skew > 500 ms | `lantern_hlc_skew_clamped_total` (planned — #180/#182; until then watch NTP) | Fix NTP. Convergence preserved, but the drifted peer's stamps land behind real wall time. |
| Network partition < tombstone TTL | `replication_lag_seq` spike; `anti_entropy_gaps_found_total` non-zero after heal | Auto-converges. No action. |
| Network partition > tombstone TTL | Same signals + possible resurrection | Verify the authoritative surviving state before readmitting the affected node. Check [gap recovery](#91-recover-a-gap-after-a-partition) and the [private recovery procedure](backup.md). |
| Causal metadata approaches its budget | For a non-zero limit, guarded `lantern_causal_metadata_entries / limit` rises; rejects or `over_limit` become non-zero | Stop new identity churn, inspect oldest retention deadline and high-water, then raise the per-kind causal budget or shorten D4 only after validating the resurrection window. Exact Delete changes barrier→tombstone but retains the slot until that floor expires/supersedes. |
| Mixed Put/Add or Delete/Add edge weights differ after lag reaches zero | Compare active D4 floors and mutation history | A floor may have expired during a long partition; reconcile that edge from an authoritative snapshot. |
| Search config mismatch | `search_config_match{peer}=0`, readiness 503 | Make search-affecting env identical; graph replication is intentionally still active. |

---

## 12. Quick smoke-test for a fresh cluster

After install, verify HA actually works:

```sh
# k8s
kubectl get pods -l app.kubernetes.io/instance=lantern
kubectl port-forward svc/lantern 6380:6380 &

# Compose
cd deploy/compose
# After completing the canonical OFF preparation and one-time initialization:
docker compose --env-file /absolute/private/off/compose.env up -d --no-build
docker compose --env-file /absolute/private/off/compose.env ps
# For OIDC use its separate canonical file and private inputs as documented.
```

Then from a host that can reach the cluster:

```sh
# OFF-only application smoke. OIDC clients must use trusted HTTPS and
# a current machine Role credential; configure those in the client application.
go run ./sdks/go/example -addr http://localhost:6380 -op put-vertices

# After readiness and data lag reach their declared bounds, compare each pod's vertex count.
for pod in lantern-0 lantern-1 lantern-2; do
  kubectl exec "$pod" -- wget -qO- http://localhost:9090/metrics \
    | grep '^lantern_vertices '
done
```

Matching counts are a smoke signal, not proof of matching values or current
policy. If convergence misses the declared deployment budget, check `lantern_replication_lag_seq` and walk
[§9.3](#93-pod-stuck-not_serving-after-restart).

### 12.1 Production rollout go/no-go

A passing smoke test, signed multi-arch image, or beta release does not establish
production availability on either architecture. The beta pre-tag gate is one
complete, exact-source local 8+4 pass on a chosen environment, not a mandatory
ARM-and-x86 comparison ([bench policy](../testbed/bench/README.md#local-pre-tag-qualification)).

Before a production HA rollout, record the target topology, server/SDK versions,
architecture, workload, resource and network budget, acceptable fail-closed
responses and client retry behavior, and explicit availability and latency
objectives. Qualify that exact deployment and source under representative
sustained load, including peer lag, Snapshot repair and rolling updates; retain
per-producer status/latency, server/replication metrics, gate verdicts and raw
evidence. An unmet objective is a **no-go** until the product or harness cause
is understood and corrected; do not discard failed runs or relax thresholds.
The previous GitHub Actions-hosted Linux/amd64 benchmark failures are real
observations, but neither an x86-specific defect nor runner noise has been
established ([#1531](https://github.com/anaregdesign/lantern/issues/1531)).
Where existing Dart clients are deployed, complete the separate physical-device
qualification in [#1530](https://github.com/anaregdesign/lantern/issues/1530)
before upgrading their server.

---

## 13. Where to file issues

- Operational surprises (a knob behaves differently than this runbook
  claims): file against the `ha` label with a `[runbook]` prefix.
- Protocol-level surprises (CRDT semantics, HLC behaviour, snapshot
  format): file against `ha` and reference the relevant RFC section.
- Performance / capacity surprises: include
  `lantern_mutation_log_entries_total`, `lantern_replication_lag_seq`,
  and `lantern_vertices`/`lantern_edges` at the time of the event.

Cross-references:
[RFC](replication.md) ·
[Helm chart](../deploy/helm/lantern/) ·
[Compose example](../deploy/compose/) ·
[README HA sections](../README.md#kubernetes-ha).
