# `authn`

Orchestrates browser login, native login and registration, session workflows,
and credential verification. Workflow inputs select the purpose and bind
accepted verification evidence to the requested operation.

The workflows call OIDC for provider verification and transaction completion,
and use the certified Security port for session and authority changes. The
transport translates HTTP and Connect requests to workflow inputs. Provider
construction supplies the verified resources.
[OIDC](../oidc/README.md) [Security](../security/README.md)
[Security transport](../securitytransport/README.md)
