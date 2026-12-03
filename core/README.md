# core

Core implements Lantern's graph storage, TTL handling, queries, and reusable
Go data structures. Each server node persists its graph and replication state
in a local database backed by [Tarp](https://github.com/anaregdesign/tarp).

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
| [Function types](model/function/) | Generic callback and loader types. |
| [MutationLog](mutationlog/) | Committed mutation history, bounded subscriptions, and WAL publication. |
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
