# Snapshot backup & restore

> Tracking: [#769](https://github.com/anaregdesign/lantern/issues/769) (epic),
> [#770](https://github.com/anaregdesign/lantern/issues/770) (engine),
> [#771](https://github.com/anaregdesign/lantern/issues/771) (this doc), and
> [#1394](https://github.com/anaregdesign/lantern/issues/1394) (durable
> receipt backup/restore).

## Private recovery for Tarp storage

Each Tarp-backed node owns its `LANTERN_DATA_DIR`. Restart reopens that
directory using the stored node identity. Keep an independent persistent
volume for each node. A backup volume can hold recovery points from multiple
nodes if each producer uses its own `LANTERN_BACKUP_INSTANCE_ID`.

Use the same [Graph Tarp budgets](env.md) for serving, `init-graph-store`,
`restore-graph-store`, and `compact-graph-store`. Restore checks value-cache
admission for the destination and verifies the restored image with a Full open.
The derived Search store has independent budgets and is rebuilt from the
selected Graph as needed. In both stores, zero selects the Tarp defaults.
These settings bound logical cache charges and B+tree workspace. Size process
and container limits separately for in-flight work, runtime overhead and the
filesystem page cache.

The Vertex header owns the absolute expiration, causal HLC, application
payload length and SHA-256 digest. GraphStore writes that header and its
attachment in the same commit. A checked header read also proves that its
exact attachment key is indexed at that cut. Full value reads, startup and
sealed Snapshot selection verify the attachment bytes against the header.
Explicit Vertices keep their original protobuf bytes, including unknown
fields. The codec verifies that the Vertex key and expiration agree with
the header. An implicit endpoint has an empty application payload. Public
backup and private Snapshot construct its wire Vertex from the header.

Lantern graph format `LGS8` stores each Edge contribution and expiration in a
Source row selected by the Edge header's Source incarnation. The header
also retains the causal reset HLC and local Add ordinal. The native
`lantern-graph-store-4` image includes the outstanding Source retirement ledger
and verifies the exact rows of each of its scopes, including those in an inactive
generation. A logical Snapshot transfers the selected Sources.
Directories and native recovery points with earlier formats require their
matching Lantern version. The GraphStore opener rejects their manifests
before applying any graph writes. Physical restore verifies the copied image
in staging and installs the destination only after validating the application
cut. Before switching versions, retain a verified private recovery
point and that binary. For graph-only transfers, export the public graph with
the old binary and import it into a fresh directory. Receipt epochs, source identities and causal history
require a private recovery point and a compatible binary.

Receipt-enabled Tarp directories use the `LNRC4` ledger manifest. It binds the
active Receipt deadline index, the original logical byte count, and the
retired policy and row witness. Group and contribution postings retain the
exact Receipt ID. Restart verifies their complete correspondence to the
primary rows in both catalogs. Retired relationship checks need no scratch
workspace. Status and
capability observations persist the Receipt clock independently of cleanup.
Expired rows can remain in a physical recovery point. Receipt status, live
usage and private Snapshot evidence use the certified clock and omit expired
results. Serving maintenance removes expired active rows in bounded turns at that clock.
Receipt writers reserve against live usage and prune only the expired rows
needed to fit the admitted write within retained count and byte limits.
The current binary rejects older Receipt manifests. Keep a verified physical
recovery point and its matching binary for rollback. A private Receipt Snapshot requires the same current, verified transfer
contract at both endpoints, including matching scope and history bindings.

The Lantern relay manifest `LNRR4` binds the released Origin frontier to its
durable proof root and certifies an ordered index of retained Originals by
Origin and sequence. One fixed 40-byte witness co-commits the latest known
local Origin sequence and Original digest. It survives retention and preserves
the separate Relay position. The private recovery point verifies this witness
with the local HLC and proof root. Earlier relay manifests require their matching binary.
Keep a verified pre-upgrade physical recovery point and the binary that
produced it. For an enrolled data author, keep `LANTERN_DATA_AUTHOR_CUSTODY_FILE`
on a separately owned persistent path outside the data and backup trees.
`data-author status` checks the stopped node against that checkpoint.
The [empty D4 enrollment workflow](ha-runbook.md#24-enroll-an-empty-d4-history)
selects the same signed genesis on every enrolled node.
`restore-graph-store` can install an enrolled image only with the matching
frozen checkpoint and exact cut. A native backup image carries the binding,
while the independent checkpoint stays with its operator. A transfer to fresh storage that must preserve Origin history and
Receipt outcomes needs a private Snapshot and its same-responder tail. Verify
both against the source before retiring the donor.

The first serving startup of a graph without a complete incoming Edge
projection builds it from committed Edge keys in bounded batches. Allow disk
space for one additional key per retained Edge and startup time for the scan
and writes. Restart retries an interrupted build before listeners start.
The same startup certifies generation-local topology stats from the
ordered Edge families. It adds one fixed-size counter row per endpoint
with a retained Edge and a corpus totals row for graph ranking. Private
backup digests cover both projections in the captured generation.

Keep the original `LOCK` file in each initialized data directory. Tarp
requires it when reopening the database. If an older direct Tarp restore
produced a directory that was never opened and has no `LOCK`, restore the
original backup into a fresh directory using the current version of Tarp.
See the [Tarp backup and restore contract](https://github.com/anaregdesign/tarp/blob/v0.23.0/docs/durability.md#maintenance-capacity-and-backup).

Before replacing a deployment with incompatible storage, verify a recovery point
using the binary that produced it. For rollback, restore that recovery point
to a fresh directory with its matching binary and follow the node and Receipt
epoch rules below. The [GraphStore specification](specification.md#transfer-boundaries-and-version-cutover)
defines the current transfer authority and unsupported-format behavior.

The backup scheduler, manual backup and final shutdown backup produce a
private `lantern-tarp-<instance hash>-<id>/` directory. Its `image/` contains
a native Tarp backup. Its `cut.json` binds that image to the node, namespace,
active generation, application revision, local relay sequence and history
digest. A separate SHA-256 covers the ordered active graph and service records,
including contribution identities, absolute expiration and causal metadata.
The producer obtains those witnesses from the pinned cut used by the native
copy. It verifies the backup's storage sequence before publishing both members
together. With nonzero `LANTERN_STORAGE_VOLUME_BUDGET_BYTES`, the attempt
reserves the encoded image size of that exact cut plus 8 KiB and one file
allowance for `cut.json` on the destination filesystem before copying.
If the allowance is too small, the attempt refuses without copying or
pruning. When temporary retention catalog runs share that filesystem,
their charge overlaps the image reservation. The cap accounts for logical
scratch, not physical allocation. Size the filesystem separately for
per-image file overhead, verification/repair workspace and retained points.

Before publishing a private point, a failed attempt removes only its own
staging directory. A missing staging name does not establish cleanup:
the producer checks the pinned directory before considering it reclaimed.
If removal also fails, the error reports both failures.
The producer retains that stage and its reservation and retries cleanup
before a later backup can create another stage. This ownership is process-local. A
parent-directory sync failure after rename is different: inspect the
returned backup point ID or restore target before retrying. The attempt
does not remove the renamed data.

The private producer captures the exact GraphStore and executor of its serving
runtime. The independent Receipt baseline identity is computed from the sealed
Snapshot stream. The installer validates the configured namespace on the
first header and builds the candidate from a rewindable source. The digest
uses bounded fragments of the Original's result and resource keys.

One physical backup or retention operation runs at a time. Manual production,
retention cleanup retries and retention previews can share one waiting slot.
Canceling a waiting call frees its slot. Further calls can retry after the
active operation or waiter finishes. The Go backup API returns
`ErrProductionBusy` when both slots are occupied, and the Settings retention
preview reports `Unavailable`. The periodic and final shutdown attempts keep
their own wait under the scheduler's existing context.
Retention previews also bound the number of members inspected inside each
point. If a complete census exceeds that bound, the preview refuses rather
than authorizing retention reduction from a partial result.

To preserve a replicated Origin or a Receipt epoch across loss of its data
volume, stop admitting mutations to that node, drain accepted operations and
quiesce incoming replication. Keep writers fenced, take a final backup and
record its `cut_sha256`, instance ID and NodeID on independent storage. An
older scheduled backup can omit acknowledged sequence numbers and Receipt
results. Restarting from it can reissue a sequence or apply a mutation again.

To recover the witnessed final point, run the server binary locally. The
target must be a new directory under an existing parent.

```sh
lantern restore-graph-store --source "$RECOVERY_POINT" \
  --target /storage/recovered --instance "$INSTANCE_ID" \
  --node-id "$NODE_ID" --cut-sha256 "$CUT_SHA256"
```

The required `--node-id` verifies the independently retained 32-hex-digit
NodeID. Restore opens the selected image in a private staging directory,
compares the recovered application and Graph state with the retained cut,
and publishes the target directory atomically after verification. Point the
same node's `LANTERN_DATA_DIR` at the restored directory. Restore native
security material and state through their separate procedures. Start a
recovered Receipt node with `LANTERN_RECEIPT_MODE=restart` and its original
configured epoch.

Set `LANTERN_STORAGE_VOLUME_BUDGET_BYTES` to cap admitted Restore image
workspace on the destination filesystem. The same setting applies to
standalone GraphOnly restore on startup. The reservation covers native
image member bytes and staging entries. Plan physical headroom for the
engine's own verification and index workspace. If logical admission fails
or the filesystem fills before selection, restore capacity and retry the
same independently witnessed source.

After an interrupted process, a remaining stage blocks a new restore to
that same destination and the error identifies its path. Keep the node
stopped, verify the source and the intended target, and clear the reported
stage only after confirming that it belongs to the interrupted attempt.
When the final rename occurred but syncing its parent failed, verify the
existing target against the witnessed cut before using it.

For a fresh standalone GraphOnly store, run `lantern init-graph-store --target
/storage/graph` under the Server's storage owner. The target must be absent
and its parent must already exist. The command prints the new Graph Origin.
For a fresh peer or a replacement with an unknown final cut, keep the former
Origin fenced and enroll a new peer Origin under the
[stopped author workflow](ha-runbook.md#24-enroll-an-empty-d4-history) or
[all-author successor workflow](ha-runbook.md#25-select-a-nonempty-d4-successor).
A Receipt epoch with unknown continuity follows the explicit new-epoch
procedure in the [HA contract](specification/ha.md#node-recovery-and-destructive-loss).

Standalone GraphOnly startup can select the newest private point when the
target is absent and `LANTERN_BACKUP_RESTORE_ON_START=true`. An existing
initialized directory takes precedence. A damaged newest point fails startup.
`LANTERN_BACKUP_RESTORE_REQUIRED=true` requires a valid Lantern manifest.
Replicated GraphOnly startup and Receipt restart always require an initialized
data directory, including one explicitly restored as described above.

Public `BackupSnapshot` and `lantern-cli dump` export the authorized logical
graph. Each Server process admits up to two concurrent logical exports on its
Tarp graph, subject to a shared export limit with private native Snapshots.
The public HTTP owner keeps its slot and logical byte reservation until
handler cleanup, even after the Graph read cut closes. Refusal by either
limit returns `ResourceExhausted` before sending any records. Retry the
entire export after a slot is available. See the
[export work metrics](observability.md#5-metrics-taxonomy) for current
reservations and capacity refusals.

Set `LANTERN_BACKUP_SNAPSHOT_MAX_LIFETIME` to a positive duration such as
`2h` to cap a stored public logical export, including a client that stops
reading its HTTP response. Choose a duration that includes the expected
transfer time of the largest legitimate export. The default `0s` leaves
this Server lifetime unset. A stalled write can then keep its read cut and
slot until the stream or connection ends. The limit applies to public OFF,
Bearer, and browser requests. An earlier client deadline still wins, and
OIDC authorization continues to govern every output unit. A timed-out
export is incomplete and must be started again.

Keep private graph storage recovery points accessible only to operators.

## Configuration

| Setting | Default | Behavior |
| --- | --- | --- |
| `LANTERN_DATA_DIR` | `tarp.db` in the Server binary | Node-owned Tarp database. Give every replica a separate persistent volume. |
| `LANTERN_BACKUP_SNAPSHOT_MAX_LIFETIME` | `0s` | Optional maximum duration for the stored public logical export and its HTTP writes. |
| `LANTERN_BACKUP_DIR` | empty | Directory for recovery points. Leave empty to disable discovery and production. |
| `LANTERN_BACKUP_ENABLED` | `false` | Enable periodic production when the destination is configured. |
| `LANTERN_BACKUP_INTERVAL` | `5m` | Interval between scheduled backups. |
| `LANTERN_BACKUP_RETAIN` | `3` | Keep this node's newest N valid points. Zero keeps all. |
| `LANTERN_BACKUP_INSTANCE_ID` | hostname | Stable ownership scope for discovery and retention in a shared backup directory. |
| `LANTERN_BACKUP_RESTORE_ON_START` | `true` | Standalone GraphOnly can recover a missing directory from the configured backup destination. |
| `LANTERN_BACKUP_RESTORE_REQUIRED` | `false` | Standalone GraphOnly requires an initialized database, including one restored from a recovery point. Receipt `fresh` rejects required restore. |

Native management can adopt the production settings for enabled, interval and
retention together. Destination, instance identity and startup restoration
remain externally configured. Reducing retention may delete older valid points
after a successful production attempt. Inspect the retention preview and retain
external copies of points you intend to keep longer.

Use the node-volume layout in the [Compose examples](../deploy/compose/) or
the [Helm chart](../deploy/helm/lantern/). Keep the data directory on a local
filesystem with the locking and flush guarantees required by Tarp. A separate
backup destination protects against loss of the live volume. Each restored
node must retain its assigned identity and join the configured native cluster
through Lantern's authenticated replication path. See the
[HA runbook](ha-runbook.md) and [replication contract](replication.md).

File-backed independent Origin recovery, Receipt Snapshot receive spools,
counted Resume scratch and database-bound ordered proofs use unnamed storage
inside the Graph volume on Linux when the filesystem supports it. Otherwise,
including on macOS, the database needs a writable, protected parent directory
on the same filesystem for private sibling files. Receive and proof scratch
unlink those names before writing data. Mount the volume at
the parent and put the Graph database in a child directory if unnamed
creation is unavailable. The Server never puts named recovery files in the
Tarp inventory or falls back to another volume. It will not adopt an
abandoned `.lantern-origin-work-*` sibling or delete an old in-engine file;
investigate those names offline before retrying.

## Compacting the node database

Tarp cleans obsolete DATA records and repacks small segments while the node
serves requests. A key-ordered checkpoint places related Vertex, Edge and
contribution values together on disk for range reads. The ordered keys already
determine scan and cursor order before the checkpoint. A checkpoint can raise
foreground write latency while it copies records.

Lantern samples write activity every 30 seconds on a serving node. Automatic
checkpoints start at 128 MiB of live records.

- **First pass after open.** A generation replacement or 16 MiB of new graph
  input qualifies after two minutes of write inactivity. A smaller backlog of
  at least 1 MiB also qualifies after an hour.
- **Later passes on the same generation.** After 30 seconds of write inactivity,
  the input threshold is the larger of 4 MiB and one sixteenth of the bytes
  retired by the previous pass. The minimum interval is the larger of 30 seconds
  and 32 times the previous pass duration. An hour of pending graph changes
  also qualifies a smaller backlog once the node is quiet and the interval
  has elapsed. A generation replacement uses the two-minute quiet period.

Tarp sorts new records and rewrites affected segments. Updates spread across
many segments, or repeated updates to shared metadata in one segment, can
still cause substantial I/O.

The worker lets retired generations, pinned readers and backups drain before
starting. It uses the previous pass’s duration and retirement statistics to
pace subsequent work. The `graphstore key-ordered compaction completed` log
reports the generation, duration, graph input bytes, and bytes unlinked or
still pinned. Those retirement counters describe old files. Filesystem
write volume requires a separate measurement.

For a planned maintenance window after a bulk import, stop one node and run
the following against its existing data directory. In HA, restart the node
and let it catch up before moving to the next one.

```sh
lantern compact-graph-store --target "$LANTERN_DATA_DIR"
```

Use the node's configured data path. Tarp acquires exclusive ownership and
performs normal open-time recovery before Lantern verifies the graph manifest.
Opening a different Tarp directory after a crash can update its recovery files,
even when Lantern rejects it. Allow disk space for replacement segments as well
as the existing data. The command reports how many
bytes Tarp unlinked. A zero-byte result can mean that all records were live.
The engine preserves graph contents, relay positions and receipt decisions.
See [Tarp’s key-ordered checkpoint contract](https://github.com/anaregdesign/tarp/blob/v0.16.0/docs/key-ordered-compaction.md)
and [the Lantern workload measurements](https://github.com/anaregdesign/lantern/issues/2251#issuecomment-7175705919).

## Public graph export and import

`lantern-cli dump` streams a logical point-in-time graph in protobuf or
NDJSON form. `lantern-cli restore` replays public Put operations with the
caller’s current authority. The export contains effective Edge weights and
the Vertex and Edge expiration times. A folded Edge with a permanent source
has no expiration. Restoring the folded weight preserves the value at the
export cut. Later changes from individual source expirations require the
original decomposition in a private recovery point. Contribution identities, insertion
history, receipt results, causal floors and private replication positions are
available through private node recovery. A folded non-finite Edge weight
cannot be submitted as a new public Put.

The private producer exports the time and duration of the last successful backup, the number of members and total bytes in that point, and a failed-attempt counter. The corresponding series are `lantern_backup_last_success_timestamp_seconds`, `lantern_backup_duration_seconds`, `lantern_backup_set_members`, `lantern_backup_set_bytes` and `lantern_backup_failures_total`.
