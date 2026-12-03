# `operationalpolicy`

Defines typed, environment-independent runtime controls and the validation of
allowed policy changes. Setting families provide their value rules, and the
policy applies validated changes to the appropriate family.

The package uses the Go standard library. Security owns the certified policy
history, the management transport adapts requests, and the provider applies
effective values to running components.
[Security](../security/README.md) [Security transport](../securitytransport/README.md)
[Provider](../../provider/README.md)
