# Server providers

The [Server composition root](../cmd) passes in a captured environment and
calls constructors with focused settings. `provider.go` assembles `Config`
from the [envconfig schema](../internal/envconfig) and the typed operational
settings and validation in [config](../internal/config). The security command
paths use the same captured input and enforce their own material checks.

Serving constructors open and certify the [data runtime](../internal/dataruntime)
and native [security](../internal/security) before composing peer replication
and public transport. Listener, observability, orderly shutdown, backup, and
repair constructors use the certified runtime and the settings they require.
[service](../service) supplies the public Connect and lifecycle adapters;
[securitytransport](../internal/securitytransport) supplies authentication
and Security management adapters.
