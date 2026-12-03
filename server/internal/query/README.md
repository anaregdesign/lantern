# `query`

Owns bounded search execution and result paging. Request validation captures
limits and admission policy. The engine uses its consumer-defined `Reader`
to build a result and retains cursor sessions for subsequent pages. Sessions
use the [bounded LRU](../../../core/cache/lru/) for eviction. The query engine
owns cursor signing, expiry, admission and the lifetime of cloned result pages.

The implementation uses Core search and generated `pb` query types, Server
configuration and the shared RPC wire helpers. The data runtime supplies a
publication-aware reader and owns authorization and namespace admission.
Provider composition supplies the operational controls and metrics observes
terminal outcomes. [Core search](../../../core/search/README.md)
[Configuration](../config/README.md) [RPC wire](../rpcwire/README.md)
[Data runtime](../dataruntime/README.md) [Metrics](../../metrics/README.md)
