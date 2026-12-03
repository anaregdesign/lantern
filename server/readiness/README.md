# `readiness`

Owns the load-balancer readiness and drain gate. Its health setter port
publishes the same effective readiness to the gRPC health service that the
HTTP readiness handler observes.

The package uses Connect's gRPC health types and Go synchronization. Provider
constructs the gate and binds the probes. Command lifecycle reports drain and
application readiness. [Provider](../provider/README.md) [Server command](../cmd/README.md)
