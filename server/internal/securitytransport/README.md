# `securitytransport`

Adapts certified Security and authentication workflows to Connect and HTTP.
Management handlers and browser or native routes own decoding, response
encoding and transport-specific request checks. The adapters call into the
workflow and authority owners for their decisions.

The package uses generated `pb` handlers and the strict RPC wire helpers.
Authentication, Authorization, OIDC, Operational Policy and Security supply
the relevant workflow and policy types. Provider binds these adapters to the
public listeners. [RPC wire](../rpcwire/README.md) [Authentication](../authn/README.md)
[Authorization](../authz/README.md) [OIDC](../oidc/README.md)
[Operational policy](../operationalpolicy/README.md) [Security](../security/README.md)
[Provider](../../provider/README.md)
