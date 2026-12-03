# `membershippublisher`

The membership publisher executable reads file-based command inputs, starts the
publisher, and handles process cancellation. It uses standard flag, signal and
JSON support for the executable boundary.

Membership verification, transitions and output persistence are implemented in
the operator package composed by this command.
[Membership publisher](../../internal/membershippublisher/README.md)
