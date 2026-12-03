# `metrics`

Owns Lantern's Prometheus collectors and sampling adapters. Domain observations
from replication, query execution and cache or runtime sampling update the
corresponding metric families.

The package uses Prometheus and accepts Core and Query observation types.
Provider supplies the registry and main command composition starts the
samplers using the corresponding runtime owners.
[Query](../internal/query/README.md) [Provider](../provider/README.md)
[Server command](../cmd/README.md)
