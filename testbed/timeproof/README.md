# Configured-source proof

## OFF

This is a separate, opt-in normal-build OFF proof. It does not replace OIDC's
schema-3 proof, controlled functional validation, or release performance gates.
Execution currently selects Linux arm64/amd64 with the existing read-only
`/etc/ntp.conf` containing exactly `server time.asia.apple.com` and a newline.
It never changes host settings, time services, privileges or network policy.

The default launcher provisions membership and prepares one signed empty GraphOnly D4
genesis for the three reserved nodes. The stopped preparation uses the exact
normal-build child executable to create each Graph and its independent author
custody. GraphOnly preparation makes no time acquisition. Each of the three
serving children verifies and selects that genesis using its own qualified
workload time before it adopts the reserved listeners.

Prepare from a clean exact source, using the repository-pinned Go binary. The
preparation directory must be new and outside the checkout. This builds the
normal App test child and existing fixture provisioner from a read-only Git
export (excluding ignored inputs), verifies cached modules, then checks identity
without constructing a source owner:

```sh
python3 -B testbed/timeproof/off_source.py prepare --root "$PWD" \
  --prepared /absolute/new/preparation --go /absolute/pinned/bin/go
```

The returned preparation digest is a trusted input for the one allocated run.
Only after its execution scope and selected environment are approved:

```sh
python3 -B testbed/timeproof/off_source.py run --root "$PWD" \
  --prepared /absolute/new/preparation --prepared-sha256 PREPARATION_DIGEST \
  --evidence /absolute/new/evidence --execute
```

The run consumes its preparation allocation even on failure. It starts three
children once, retaining their own reserved listeners and production App/Wire
composition. The complete launch-through-wait window is at most 120 seconds.
Normal work, including stopped preparation, stays inside 89 seconds and stop
is sent by 90 seconds. Each owner keeps the existing 45-second first
anchor wait and 3-second exchange. All startup/retry/background transactions
count toward aggregate attempts/writes <=12. Only complete, stable post-join
rows with positive installations and no failed/denied/in-flight owner qualify.
Timeout, kill, missing counters, source drift and failed wire checks remain
FAIL. Missing startup counters are unavailable, not zero. There is no automatic
retry, replacement child, environment switch or threshold change.
Both MONOTONIC and suspend-inclusive BOOTTIME drive execution deadlines and the
short-period watchdog. A resume beyond the budget proceeds to cancellation and
termination without continuing normal configuration or wire work.

Preserve the command's receipt digest through a trusted same-run channel. A
receipt cannot attest its own trust. Verify it against the same clean source:

```sh
python3 -B testbed/timeproof/off_source.py verify --root "$PWD" \
  --prepared /absolute/new/preparation --prepared-sha256 PREPARATION_DIGEST \
  --evidence /absolute/new/evidence --trusted-receipt-sha256 RECEIPT_DIGEST
```

The current receipt binds the exact preparation executable, retained
provisioner logs, and the genesis certificate and roster to the original run
directory. Each child's adoption record identifies the certificate and roster
accepted by the production runtime. The verifier checks those digests, the
reserved listeners, phase order, raw child transcripts, App and Wire
completion, closed workload refusal, final counters, and process exits.
Reaping a killed process does not establish graceful join. Readiness
and replication reads may poll within the fixed window; no source preflight
probe or source-owner restart occurs. Final counters prove actual transaction
accounting; passive polling is not an atomic network transaction limiter.

## Three-node OFF Receipt

Add `--profile receipt` to each `prepare`, `run`, and `verify` invocation
and use new preparation and evidence directories. The profile is covered by
the trusted preparation digest. A GraphOnly preparation cannot launch or
verify a Receipt run.

For Linux containers on Docker Desktop, put both writable proof directories on
a native Linux volume. On a macOS-backed bind mount the controlled App returned
`ENOENT` when Tarp resized an already unlinked scratch index through its open
file descriptor. The same controlled App started on an ext4 volume. The exact
checkout and the configured UTC source file can be mounted read-only.

The fixture prepares three distinct enrolled Graph Origins with the same
reviewed `restart` Receipt epoch and policy, then signs the exact typed genesis
with separate offline issuance custody. Three stopped Receipt initializers
each own a real configured UTC lease. The three normal serving Apps each own
a separate lease for genesis activation and serving. The report retains the
six terminal observations with initialization and serving totals and allows
at most twelve attempts and twelve writes in total. An unavailable
initializer observation leaves the run unqualified. There is one attempt
per process lifecycle and no replacement process.

Preparation is limited to 52 seconds. Public and private wire checks finish
by 98 seconds, normal work by 100 seconds, stop by 102 seconds, and the total
launch-through-wait window remains 120 seconds. The Receipt profile uses
the same configured input, separate active and suspend-inclusive deadline
checks, and native acquisition limits as the default proof.

The normal Apps reconcile their selected certificate, roster, distinct
Origins, common Receipt pair and monotonic persisted high-water with the
original initializer transcripts. Public OFF traffic verifies a normal
write across the cohort and checks that Receipt capability reveals no
policy or endpoint. The mutually authenticated peer probes verify the
other two Origins and their required Receipt Snapshot format. A successful
run qualifies the OFF Receipt startup, serving and private-wire profile.
Public authenticated Receipt Originals and interruption through a
Snapshot selection have their own evidence.

## Three-node OIDC GraphOnly

The OIDC GraphOnly collector uses its own preparation and receipt schema.
It compiles the normal App child, the authority exporter, and authfixture
from the same read-only tracked export. Identity mode verifies the selected
revision, target, pinned Go version, and executable digest before any
listener, App, or source owner is constructed.

```sh
python3 -B testbed/timeproof/oidc_graph_only_source.py prepare --root "$PWD" \
  --prepared /absolute/new/oidc-preparation --go /absolute/pinned/bin/go

python3 -B testbed/timeproof/oidc_graph_only_source.py run --root "$PWD" \
  --prepared /absolute/new/oidc-preparation --prepared-sha256 PREPARATION_DIGEST \
  --evidence /absolute/new/oidc-evidence --execute

python3 -B testbed/timeproof/oidc_graph_only_source.py verify --root "$PWD" \
  --prepared /absolute/new/oidc-preparation --prepared-sha256 PREPARATION_DIGEST \
  --evidence /absolute/new/oidc-evidence --trusted-receipt-sha256 RECEIPT_DIGEST
```

The single allocated run owns three stopped security initializers and three
normal serving Apps with distinct enrolled Graph Origins. The selected
Linux environment and read-only UTC source are the same as for OFF. Fixture
execution is limited to 70 seconds and the whole preparation stage to 85
seconds. Wire checks finish within 155 seconds, normal work stops by 160
seconds, and graceful stop is sent within 162 seconds. Termination starts
at 170 seconds and kill at 176 seconds. The absolute run limit is 180 seconds
on both active and suspend-inclusive clocks. All six terminal owner
observations together must fit twelve attempts and twelve writes.

The collector checks strict public Health, each member's independently
provisioned current OIDC profile, disabled Receipt capabilities, one
acknowledged Graph write, and exact reads on all three members. Each App uses
its private authenticated clients to certify the other two Origins and their
GraphOnly Snapshot format. The verifier also binds the exact signed genesis,
owned listeners, phase order, closed authority, process exits and counters.

The fixture directory and raw process transcripts are private temporary
state on the same volume as the retained evidence. Keep the prepared and
evidence directories on native Linux storage. The evidence contains only
sanitized provisioning and wire observations, phase records, counters, and
the public signed genesis artifacts. The collector removes its private
temporary state after joining the children. An interrupted or failed
allocation cannot be reused. Preserve both digests through a trusted
same-run channel when collecting qualification evidence.

## Network-free tests

Network-free tests use synthetic receipts/processes, not a real time source:

```sh
python3 -B -m unittest discover -s testbed/timeproof -p '*_test.py'
```

Builds tagged `lantern_test_time` omit the normal child entry entirely. The
normal child's identity-only operation returns before any listener, App,
native sampler or source owner is constructed. Controlled-source mechanism
tests remain functional evidence and cannot qualify this normal-source run.
