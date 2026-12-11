# OFF configured-source proof

This is a separate, opt-in normal-build OFF proof. It does not replace OIDC's
schema-3 proof, controlled functional validation, or release performance gates.
Execution currently selects Linux arm64/amd64 with the existing read-only
`/etc/ntp.conf` containing exactly `server time.asia.apple.com` and a newline.
It never changes host settings, time services, privileges or network policy.

The launcher provisions membership and prepares one signed empty GraphOnly D4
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

Network-free tests use synthetic receipts/processes, not a real time source:

```sh
python3 -B -m unittest discover -s testbed/timeproof -p '*_test.py'
```

Builds tagged `lantern_test_time` omit the normal child entry entirely. The
normal child's identity-only operation returns before any listener, App,
native sampler or source owner is constructed. Controlled-source mechanism
tests remain functional evidence and cannot qualify this normal-source run.
