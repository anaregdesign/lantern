# `authz`

Compiles permission rules and role assignments into immutable policy and
principal access views. Scope operations use the resulting prefix ranges.
Authorization explanations refer to the same compiled rules.

The package uses the Go standard library and the [Core LRU](../../../core/cache/lru/).
Each immutable policy owns its compiled scopes and their charge and
synchronization. Security owns the authoritative policy lifecycle. Transport
and fixture callers use the compiled model for admitted checks or reporting.
[Security](../security/README.md) [Security transport](../securitytransport/README.md)
