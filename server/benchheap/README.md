# `benchheap`

Owns the private retained-heap benchmark protocol. The store publishes session
and sample files, and the driver requests and validates measurements. The
platform store handles exclusive ownership and file permissions.

The package uses Go's runtime metrics and filesystem APIs. Benchmark-tagged
Server code produces samples, and benchmark drivers read them.
[Server command](../cmd/README.md) [Data runtime](../internal/dataruntime/README.md)
