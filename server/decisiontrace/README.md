# `decisiontrace`

Captures bounded diagnostic events and startup attempts. Callers install
collectors in a context or startup observer, and the package returns detached
diagnostic records. Events carry evidence only.

The implementation uses standard-library synchronization and JSON. Fixture
commands, provider startup, authentication, security transport and data runtime
supply the observed decisions.
[Authentication](../internal/authn/README.md) [Security](../internal/security/README.md)
[Data runtime](../internal/dataruntime/README.md)
