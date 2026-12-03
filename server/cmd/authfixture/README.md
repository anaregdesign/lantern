# Authentication fixture command

This validation command prepares and runs configured Server cohorts for the
repository's authentication acceptance gates. Fixture setup owns child process
inputs, listener adoption, and evidence capture. The launch stage hands a
complete, filtered environment to the Server child.

- [commandenv](../commandenv) supplies the inherited process input;
  [listenerlaunch](../../internal/listenerlaunch) supplies the adoption protocol.
- [provider](../../provider) validates configuration and material through the
  same paths used by the Server command.
- [security](../../internal/security), [peerauth](../../internal/peerauth), and
  [oidc](../../internal/oidc) supply the underlying typed security primitives.
  [securitytransport](../../internal/securitytransport) and
  [readinessdiag](../../internal/readinessdiag) supply the acceptance-facing
  transport and readiness checks.
