# `lifecyclepolicy`

Owns immutable effective lifecycle settings and the rules for admitting a
shutdown plan. The policy owner publishes effective settings, and shutdown
reads one typed plan against the captured policy.

The model uses the Go standard library. The Server's HTTP lifecycle consumes
it, and provider composition installs the managed run-time bindings through
the service.
[Service](../../service/README.md) [Provider](../../provider/README.md)
