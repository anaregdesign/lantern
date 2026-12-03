# core

Core implements Lantern's graph storage, TTL handling, queries, and reusable
Go data structures. Each server node persists its graph and replication state
in a local database backed by [Tarp](https://github.com/anaregdesign/tarp).

## Graph package boundaries

| Package | Responsibility | Typical change |
| --- | --- | --- |
| [`graph`](graph/) | Logical Edge identity and values, contribution folding, detached Graph results, and reusable algorithms. | Edge arithmetic or traversal over supplied adjacency. |
| [`graphcache`](graphcache/) | Live Graph consistency, mutation admission, index and residency updates, and the read cut admitted to a query. | A mutation or query that must observe one consistent live Graph. |
| [`graphstore`](graphstore/) | Durable row representation, pinned views, and atomic updates and generation publication over Tarp. | Physical encoding, durable reads, or committing a graph generation. |

```mermaid
graph TD
    C[graphcache] --> G[graph]
    C --> S[graphstore]
    S --> G
    S --> T[Tarp]
```

A durable mutation stages its row changes through GraphStore and coordinates
their publication with the live GraphCache views. A read uses the admitted
GraphCache cut or a pinned GraphStore view. The traversal calculation receives
the selected adjacency and produces a detached Graph result.

During serving, GraphCache reclaims expired Tarp rows in cooperative turns.
Each turn admits at most four existing row/byte chunks and yields at the first
chunk boundary after five milliseconds of work. The worker resumes unfinished
scans after a one-millisecond delay and keeps its ordered cursor across policy
worker restarts. A pass uses one expiry
cutoff. A backward wall-clock observation restarts discovery at the earlier
cutoff, and selecting a new Graph generation restarts its key scan. Each
pending chunk still rechecks the writer cut and acknowledges its committed
effects before advancing the cursor.

Completed sweeps report their aggregate expiry counts and active work time.
Structural Edge cleanup keeps its existing tail budget and may inspect every
Source of a selected Edge. Startup expiry runs to completion before serving.

## Subpackages

| Path | Description |
| --- | --- |
| [Cache](cache/) | Generic in-memory cache with TTL. |
| [Priority queues](collection/pq/), [sets](collection/set/), [slice operations](collection/slice/) | Generic data structures and collection operations. |
| [Pub/sub](concurrent/pubsub/) | Typed topics and subscriptions. |
| [Graph](graph/) | In-memory graph model and traversal/scoring helpers. |
| [GraphCache](graphcache/) | TTL and causal ordering for Vertices and Edges, with synchronous query indexes. |
| [GraphStore](graphstore/) | Ordered graph and service records, atomic updates, Snapshot, and recovery. |
| [HLC](hlc/) | Hybrid logical timestamps and restore floors. |
| [LLM](llm/) | Model interface and structured-output adapters. |
| [MutationLog](mutationlog/) | Committed mutation history, bounded subscriptions, and WAL publication. |
| [FileWAL](filewal/) | Native WAL framing, path leases, durable tip witnesses, and recovery. |
| [MutationReceipt](mutationreceipt/) | Bounded receipt and epoch tracking. |
| [NLP](nlp/) | Term dictionary and bag-of-words collections. |
| [PrivateFile](privatefile/) | Platform-specific private file handling. |
| [Search](search/) | Text analysis, indexing, and ranking. |

Core packages have no dependencies on other Lantern modules. Each package
README lists its main dependencies and consumers.

For network delivery, `mutationlog.Log.SubscribeStream` returns a subscription
with separate `Entries`, `Done`, `Err` and `Close` methods. Watch `Done` while
performing a blocking send: live overflow reports `ErrSubscriptionLost` before
queued delivery drains. Revalidate the committed cursor to decide whether
retained replay can resume or a Snapshot is required. `Close` unregisters and
joins the delivery goroutine. The channel helpers use the same subscription
engine; normal log closure still drains the ordered committed tail.
