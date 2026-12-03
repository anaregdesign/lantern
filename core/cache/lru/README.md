# LRU

The typed cache retains optional values under both entry and logical-byte
limits. Callers account for key, value and metadata costs and synchronize
access. A caller can still hold an evicted immutable value and must budget that
lifetime separately.

The cache owns recency, capacity eviction, per-key invalidation and counters.
Consumers own TTL, authorization, generation or revision checks, misses and
load admission.
