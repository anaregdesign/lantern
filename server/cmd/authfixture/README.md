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

For OIDC Receipt, the fixture calls `init-security --data-author` on each
node with its independent custody directory and established Receipt policy.
It verifies the stopped state before preparing the signed genesis. The
ordinary first App selects D4 using its own provisioned OIDC time owner.

For an unsupervised OFF GraphOnly cohort, `-prepare-data-author-startup` serves
the same metadata handoff without acquiring workload time. It provisions each
empty Graph, verifies the donor proposal and signs the shared genesis offline.
Each member receives both genesis file paths and its own custody path. The
first Server start selects genesis using that Server's workload time owner.

The OFF GraphOnly Compose fixture uses the same first-start handoff. Generate
the fixture, then run `-compose -directory DIR -prepare-data-author-startup
/absolute/runner` with all three workload volumes stopped and before starting
membership renewal. The runner accepts a service name followed by the normal
`data-author` command. It runs the exact serving image with only that service's
Graph and author custody volumes, read-only configuration, and its read-only
Snapshot spool for configuration validation.
Enrollment and initialization return JSON. The donor returns an ASCII base64
proposal, which the host fixture verifies and signs using its offline operator
key. Each workload receives the same certificate and original signed roster.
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
