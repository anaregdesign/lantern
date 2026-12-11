# Authentication fixture command

This validation command prepares and runs configured Server cohorts for the
repository's authentication acceptance gates. Fixture setup owns child process
inputs, listener adoption, and evidence capture. The launch stage hands a
complete, filtered environment to the Server child.

When a fixture includes a private data listener, `-serve` initializes each
native Graph and its independent Author custody checkpoint before the Server
adopts its listeners. The fixture verifies the original signed workload roster,
obtains the stopped donor's proposal, signs it in the fixture operator's
custody and activates the same empty D4 epoch on every member. Native Receipt
fixtures use restart mode after this explicit initialization. Each serving
process receives its own workload key and custody path.

An external local supervisor can use `-bootstrap-data-authors` with the
absolute path to its selected Server binary when generating an unsupervised
fixture. This runs the same stopped data-author commands before emitting the
fixture metadata.

For an unsupervised OFF GraphOnly cohort, `-prepare-data-author-startup` serves
the same metadata handoff without acquiring workload time. It provisions each
empty Graph, verifies the donor proposal and signs the shared genesis offline.
Each member receives both genesis file paths and its own custody path. The
first Server start selects genesis using that Server's workload time owner.

- [commandenv](../commandenv) supplies the inherited process input.
  [listenerlaunch](../../internal/listenerlaunch) supplies the adoption protocol.
- [provider](../../provider) validates configuration and material through the
  same paths used by the Server command.
- [security](../../internal/security), [peerauth](../../internal/peerauth), and
  [oidc](../../internal/oidc) supply the underlying typed security primitives.
  [securitytransport](../../internal/securitytransport) and
  [readinessdiag](../../internal/readinessdiag) supply the acceptance-facing
  transport and readiness checks.
