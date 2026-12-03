# `authz`

Compiles permission rules and role assignments into immutable policy and
principal access views. Scope operations use the resulting prefix ranges.
Authorization explanations refer to the same compiled rules.

The package uses the Go standard library. Security owns the authoritative
policy lifecycle, and transport and fixture callers use the compiled model for
admitted checks or reporting.
[Security](../security/README.md) [Security transport](../securitytransport/README.md)
