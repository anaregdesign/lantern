# Cache

`Cache` stores values and expiration deadlines. `LoadingCache` adds a
caller-supplied loader, and the residency methods let GraphCache load cold
values while retaining their keys and deadlines.

`loading.go` defines the loader signature at its point of use and delegates
writes and TTL handling to `Cache` in `cache.go`.
`residency.go` implements the cold-value path against the same entries
and lock. [GraphCache](../graphcache/) and [GraphStore](../graphstore/)
use the shared liveness rule. Server data execution and backup also use it.

[lru](lru/) supplies typed count- and byte-bounded eviction for optional
values. The consumer owns synchronization, entry costs, object lifetime and
validity. Authorization uses it for immutable scopes scoped to one policy.
