# `query`

Owns bounded search execution and result paging. Request validation captures
limits and admission policy. The engine uses its consumer-defined `Reader`
to build a result and retains cursor sessions for subsequent pages. Sessions
use the [bounded LRU](../../../core/cache/lru/) for eviction. The query engine
owns cursor signing, expiry, admission and the lifetime of cloned result pages.
In-flight session copies have a separate aggregate logical-byte limit equal to
the configured retained-session byte limit. When a copy cannot be reserved, the
first page still returns with the existing limited-continuation result.
Stored full-Vertex searches also borrow the public request's transport byte
reservation for ranked attachment hydration and detached cursor pages.

The implementation uses Core search and generated `pb` query types, Server
configuration and the shared RPC wire helpers. The data runtime supplies a
publication-aware reader and owns authorization and namespace admission.
Durable GraphOnly and Receipt runtimes rank against one certified Graph and
Search cut. Subsequent writes can proceed while ranking uses the owned cut.
Provider composition supplies the operational controls. The engine emits
terminal outcomes through its observation callback. The data runtime binds
metrics and tracing to the same event. [Core search](../../../core/search/README.md)
[Configuration](../config/README.md) [RPC wire](../rpcwire/README.md)
[Data runtime](../dataruntime/README.md) [Metrics](../../metrics/README.md)
