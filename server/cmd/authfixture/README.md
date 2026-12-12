# Authentication fixture command

This validation command prepares and runs configured Server cohorts for the
repository's authentication acceptance gates. Fixture setup owns child process
inputs, listener adoption, and evidence capture. The launch stage hands a
complete, filtered environment to the Server child.

When a fixture includes a private data listener, `-serve` initializes each
native Graph and its independent Author custody checkpoint before the Server
adopts its listeners. The fixture verifies the original signed workload roster,
obtains the stopped donor's proposal, signs it in the fixture operator's
custody and arranges selection of the same empty D4 epoch on every member.
Each serving process receives its own workload key and custody path.

An external local supervisor can use `-bootstrap-data-authors` with the
absolute path to its selected Server binary when generating an unsupervised
fixture. The setup completes stopped preparation before emitting the node
environments.

`-mode oidc -allocated-nodes 3 -serve /absolute/server -qualify-oidc-graph-only`
prepares three new GraphOnly nodes with distinct enrolled Origins and one
signed genesis. Each first App selects that genesis using the same OIDC time
owner it uses for serving. The fixture completes one authenticated public
Vertex write, reads the same value on all three members, verifies the private
GraphOnly Snapshot format and matching write frontier over mTLS, and checks
that every public Receipt capability is disabled. The `oidc_graph_only_proof`
metadata identifies the observed Origins and the signed artifacts supplied to
the children. This scope covers startup, profile and replication. Clock
provenance depends on the supplied executable and needs its own evidence.

The configured-source collector owns all six listener reservations. It calls
`-mode oidc -qualify-oidc-graph-only -prepare-data-author-startup /absolute/server`
with its three public ports, three private peer ports and an absolute same-source
`-authority-provisioner`. The fixture runs one joined `init-security` per node
and then builds the signed, unselected GraphOnly genesis. It returns private
node inputs and an `oidc_graph_only_preparation` record with the certificate and
roster digests and the three expected Origins. The collector starts and joins
the Apps, which select the genesis and perform the live checks. Retain the
fixture directory as private working state. The preparation record contains no
workload secrets.

For OIDC Receipt, the fixture calls `init-security --data-author` on each
node with its independent custody directory and established Receipt policy.
It verifies the stopped state before preparing the signed genesis. The
ordinary first App selects D4 using its own provisioned OIDC time owner.

An unsupervised three-member OIDC Receipt bootstrap can specify
`-retain-data-author-operator-key /absolute/offline/operator.key` for tests that
need to sign a successor. Place the new file in an existing canonical owner-only
directory outside the fixture. The command writes a private PKCS#8 PEM file
exclusively. Keep it offline with the retained genesis issuance custody and
outside every serving mount and evidence archive.

For an unsupervised OFF GraphOnly cohort, `-prepare-data-author-startup` serves
the same metadata handoff without acquiring workload time. It provisions each
empty Graph, verifies the donor proposal and signs the shared genesis offline.
Each member receives both genesis file paths and its own custody path. The
first Server start selects genesis using that Server's workload time owner.

For configured-source qualification of an unsupervised OFF Receipt cohort, add
`-receipt` to `-mode off -prepare-data-author-startup /absolute/server` and
supply three public ports and three private peer ports. The fixture generates
one common Receipt epoch and policy in restart mode and verifies all three
inputs. It runs normal `data-author init --json` once per node in parallel,
then signs one exact genesis through offline Receipt issuance. Each private
`node-0-author-init.log` through
`node-2-author-init.log` retains the corresponding initializer's complete JSON
stdout with its final acquisition counters and qualified upper bound. The
fixture checks the measured Origin and high-water against the stopped native
cut. The supervisor counts these three initializers together with the three
first-start App owners for the configured-source budget.

The Compose fixture uses the same first-start handoff for OFF GraphOnly and
OIDC Receipt. Run `-compose -directory DIR -prepare-data-author-startup
/absolute/runner` with all three workload volumes stopped and before membership
renewal. The runner accepts a service name followed by the normal
`data-author` command and runs the exact serving image using that service's
Graph and independent author custody volumes and read-only configuration.
OFF GraphOnly prepares its original volumes through enrollment and initialization.
OIDC Receipt reads its exact empty policy, epoch and Origin through
`data-author status --json` after each node's `init-security --data-author`.
Those stopped commands have no workload time acquisition. The donor returns
an ASCII base64 proposal for the host to verify and sign with its offline
operator key. Each workload receives the same certificate and signed roster.
The fixture bounds D4 coverage to 25 minutes from the original membership
issue time to cover preparation and the longest benchmark. The renewed
workload membership lease retains its independent deadline.

- [commandenv](../commandenv) supplies the inherited process input.
  [listenerlaunch](../../internal/listenerlaunch) supplies the adoption protocol.
- [provider](../../provider) validates configuration and material through the
  same paths used by the Server command.
- [security](../../internal/security), [peerauth](../../internal/peerauth), and
  [oidc](../../internal/oidc) supply the underlying typed security primitives.
  [securitytransport](../../internal/securitytransport) and
  [readinessdiag](../../internal/readinessdiag) supply the acceptance-facing
  transport and readiness checks.
