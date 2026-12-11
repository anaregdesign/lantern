# Enroll the Compose data authors

Every private data peer, including a single provisioned OIDC Server, needs
an active D4 author checkpoint before serving. These steps create empty
history on new Graph Origins. Use the
[D4 recovery procedure](../../docs/ha-runbook.md#25-select-a-nonempty-d4-successor)
for retained or replacement history.

Set `LANTERN_AUTHOR_CUSTODY_ROOT` in the private Compose env file to an
absolute path on separately managed durable storage. Before setup, create
distinct empty `lantern-0`, `lantern-1` and `lantern-2` directories there with
mode `0700` and the configured Server UID/GID. Each Server has exclusive
access to its own directory under `/var/lib/lantern-author`. Preserve
`custody.json` and its lock sidecars across restart and keep that storage
outside Graph, Search, Backup and their rollback or restore lifecycle.
The bind mount requires each directory to exist.

Use the `dc` command from the [OFF guide](README.md#off-explicit-private-peer-preparation)
or the [OIDC guide](oidc-ha/README.md#explicit-first-initialization). Keep the
Servers stopped and the membership publisher active. Use the same selected
immutable Server image for these commands and normal startup. The example
uses `jq` to read the enrollment JSON.

## Verify the workload identities and initialize each Graph

Create a new mode `0700` operator artifact directory outside the serving
mounts. The commands below save the verified public enrollment values there
for review. Use the selected UID/GID for any files
the stopped Server commands will need to read.

```sh
artifacts=/absolute/private/d4-genesis
umask 077
mkdir "$artifacts"
for node in lantern-0 lantern-1 lantern-2; do
  dc run --rm --no-deps -T "$node" data-author enrollment > "$artifacts/$node.enrollment.json" || exit
done
```

Verify that the three records share the expected `domain_sha256` and have
three distinct `member_id` and `public_key` values. Match each record to its
independently approved data workload in the signed roster. Review the values
before using them to create the irreversible local identity binding.

```sh
for node in lantern-0 lantern-1 lantern-2; do
  record="$artifacts/$node.enrollment.json"
  domain=$(jq -er '.domain_sha256' "$record") || exit
  member=$(jq -er '.member_id' "$record") || exit
  public_key=$(jq -er '.public_key' "$record") || exit
  dc run --rm --no-deps -T "$node" data-author init --target /state/graph \
    --domain-sha256 "$domain" --member-id "$member" --public-key "$public_key" || exit
  dc run --rm --no-deps -T "$node" data-author status --target /state/graph || exit
done
```

Each stopped node must report a different newly allocated Graph Origin and
`phase unenrolled`. In Receipt mode check that all three report the same
nonzero Receipt epoch and policy SHA-256. Preserve these Graph Origins and their node
mapping. They differ from the workload Member IDs.

## Review and activate one common certificate

Copy the exact current **data** membership manifest into
`$artifacts/data-roster.json`. In the OIDC layout the current data manifest
for `lantern-0` is `material/identity/nodes/node-1/membership/data.json`
under `LANTERN_HA_PRIVATE_DIRECTORY`. In OFF use the current published
manifest selected by `lantern-0`'s `LANTERN_PEER_MEMBERSHIP_FILE` from its
host-side configuration mount. Retain the signed manifest bytes without
reformatting. `data-author enrollment` reports `roster_sha256` for the exact
file it observed. The publisher can renew a lease between observations, so
compare the digest with the specific copied roster version under review.

Create `$artifacts/plan.json` with this shape and replace every placeholder.
Use the donor `lantern-0`'s Member ID as `donor_member_id`. For the OIDC Receipt
layout, set `format` to `receipt` and add a `receipt` object containing the exact
`epoch`, `retention`, `max_entries` and `max_bytes` from the serving configuration.
The donor verifies that these inputs produce the epoch and fingerprint reported
by the stopped ledger. The OFF GraphOnly layout uses the plan below. Choose RFC3339 UTC
bounds with `starts` inside the copied roster's signed lease. The whole
qualified observation must fall inside the planned interval when activating.
Choose `ends` within the intended operating window and the configured Delete
tombstone retention. Schedule a certified successor before coverage expires.

```json
{
  "domain_sha256": "REVIEWED_DOMAIN_SHA256",
  "donor_member_id": "MEMBER_ID_0",
  "format": "graph-only",
  "starts": "REVIEWED_START_RFC3339",
  "ends": "REVIEWED_END_RFC3339",
  "authors": [
    {"member_id": "MEMBER_ID_0", "origin": "GRAPH_ORIGIN_0", "public_key": "WORKLOAD_KEY_0"},
    {"member_id": "MEMBER_ID_1", "origin": "GRAPH_ORIGIN_1", "public_key": "WORKLOAD_KEY_1"},
    {"member_id": "MEMBER_ID_2", "origin": "GRAPH_ORIGIN_2", "public_key": "WORKLOAD_KEY_2"}
  ]
}
```

Use the stopped donor's own workload key for the proposal. Keep the
operator signing key with the operator. Only the plan and public signed
artifacts are mounted in these stopped Server commands. Keep binary output
files out of terminal output by using `-T` and redirecting stdout.

```sh
(set -C; dc run --rm --no-deps -T --volume "$artifacts:/d4-input:ro" lantern-0 \
  data-author propose-genesis --target /state/graph \
  --plan /d4-input/plan.json --roster /d4-input/data-roster.json > "$artifacts/proposal.bin")
```

On the offline operator host, invoke the `lantern` binary compiled from the
selected Server source with the original data membership signing key. For
generated OIDC this key is `operator/custody/data-signing-key.pem`. Set
`data_operator_key` to its absolute operator-host path. The
command verifies the donor proposal against the exact reviewed plan and
signed roster. For Receipt, set `data_receipt_issuance` to an existing `0700`
directory in offline operator custody, outside serving mounts and Graph backups.
Retain it for later rotations. Transfer the certificate back to the artifact directory.

```sh
(umask 077; set -C
 format=$(jq -er '.format' "$artifacts/plan.json") || exit
 set --
 if [ "$format" = receipt ]; then
   set -- --issuance-directory "${data_receipt_issuance:?set the offline receipt issuance directory}"
 fi
 lantern data-author sign-genesis \
  --plan "$artifacts/plan.json" --roster "$artifacts/data-roster.json" \
  --proposal "$artifacts/proposal.bin" --operator-key-file "$data_operator_key" "$@" \
  > "$artifacts/certificate.bin")
```

Use the same certificate and roster bytes on all three stopped nodes.

```sh
for node in lantern-0 lantern-1 lantern-2; do
  dc run --rm --no-deps -T --volume "$artifacts:/d4-input:ro" "$node" \
    data-author activate-genesis --target /state/graph \
    --certificate /d4-input/certificate.bin --roster /d4-input/data-roster.json || exit
  dc run --rm --no-deps -T "$node" data-author status --target /state/graph || exit
done
```

Proceed to the applicable first-start instructions after all three report
`phase active` and `epoch 1`, with the same certificate digest printed by
activation. Retain the exact plan, roster, proposal, certificate, and
independently owned Graph and custody state. An interrupted activation
can retry with those same artifacts while qualified authority still holds.
