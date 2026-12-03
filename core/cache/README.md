# Cache

`Cache` stores values and expiration deadlines. `LoadingCache` adds a
caller-supplied loader, and the residency methods let GraphCache load cold
values while retaining their keys and deadlines.

`loading.go` uses the loader type from [model/function](../model/function/)
and delegates writes and TTL handling to `Cache` in `cache.go`.
`residency.go` implements the cold-value path against the same entries
and lock. [GraphCache](../graphcache/) and [GraphStore](../graphstore/)
use the shared liveness rule. Server data execution and backup also use it.
