# Lantern GraphStore specification

Lantern stores typed values under ordered string keys and relates them with directed, weighted Edges. Vertex and Source lifetimes, graph queries and durable recovery are part of that contract. This document and its linked specification pages define the target of [#2415](https://github.com/anaregdesign/lantern/issues/2415) and [#2416](https://github.com/anaregdesign/lantern/issues/2416). Source, examples and earlier design documents describe particular implementations or experiments. Resolve any conflict with the target here and track the implementation gap in the owning Issue. [#2488](https://github.com/anaregdesign/lantern/issues/2488) tracks the specification and its proof gate.

## Profile and authority

- The production Server runs against a node-owned durable GraphStore. A single-node deployment has no peer workflow. A replicated deployment uses the same logical Graph contract and moves certified state over the private, authenticated, signed-membership peer plane. An explicit memory-only Core backend is suitable for embedded use and tests. Production readiness requires durable recovery.
- A deployment binds one namespace format and authentication profile when it opens its state. In OFF mode, the Server exposes the configured data surface without user authentication. In OIDC mode, every protected operation uses an admitted identity, current policy, and its authorized logical scope. Peers use private workload authority in both modes. Internal system state stays outside the public keyspace, queries, Backup and change feed. Policy provisioning and management retain their own contract in [ADR 0012](decisions/0012-oidc-prefix-rbac.md).
- GraphOnly operation omits the Receipt ledger. Receipt-enabled operation binds the ledger, current epoch and clock, and qualified status and transfer capabilities. SDKs own request identity, dispatch, deadlines and retry behavior. The Server owns the authoritative Original for every accepted Receipt operation. Transport compatibility with Connect, gRPC and gRPC-Web follows the current shared Protobuf schema.

## Logical behavior and lifetime

| Contract | Normative page |
| --- | --- |
| Keys and values, liveness and expiration, Vertex and Edge mutations, Add Sources, exact and prefix operations, mixed operations and authorization | [Graph and mutations](specification/graph.md) |
| Exact reads, ordered scans and cursors, counts, degree, traversal, ranked Search and public change and export visibility | [Reads and queries](specification/queries.md) |
| Publication and repair, Receipt, Origin and Relay, Search generations, resource admission, replay, signed Snapshot, private Backup and restore | [Durability and resource ownership](specification/durability.md) |
| Replica topology, signed workload membership, readiness and partitions, convergence, replay and destructive recovery | [High availability](specification/ha.md) |
| OFF and OIDC, credential and Principal identity, Role scopes, current authority, management and output | [Authentication and authorization](specification/security.md) |
| Public transport, capabilities, overload and cancellation, SDK retry and measured performance | [External service behavior](specification/service.md) |

Core owns logical graph rules, bounded plans and reusable primitives. Storage adapters own encoding, physical transactions, versioned read pins and cleanup. The Server data runtime owns admission, visibility, final publication and recovery. Service and private peer transport translate their wire contracts at the boundary. SDKs consume the public wire contract through client-facing APIs. Dependency direction follows the owner of the decision. A naming or package change earns completion when it removes an overlapping production responsibility.

## Transfer boundaries and version cutover

Public `BackupSnapshot` exports one authorized, pinned logical graph view with its time and scope. Values admissible at public ingress can be imported with ordinary authorized graph operations. A folded Edge export can contain a nonfinite weight. Public Put and Add refuse that input. Export grants no authority over durable node identity, membership, Relay/Origin proof, Receipt epochs or generation selection. Private Snapshot transfer uses current authenticated membership, verified identity and content, and a certified same-responder tail. Local physical restore uses the operator's verified image and the bound application witness. Restore or install keeps its destination unselected until it verifies the complete candidate.

Each durability format, wire operation and cursor has one supported current contract. Unknown, malformed, mismatched or replaced encodings fail closed before selecting durable state. An incompatible upgrade may require a fresh destination and an explicit transfer or restore workflow. The opener never silently reinterprets or initializes the incompatible directory. Preserve the current format's recovery checks and definite-versus-uncertain outcome distinctions when deleting compatibility code.

Remove the dense durable Graph/Source/Receipt mirrors and whole-history transfer builders after the supported production and recovery routes use ordered Tarp reads, bounded plans or verified streaming. Remove independent Graph-first publishers and obsolete cursor, row, archive, and peer protocol readers as their callers move to the contract above. Keep an old read pin and an accepted Original alive until their own release and settlement conditions hold. Retain historical measurements with their source and original status. [Current inventory](durable-memory-ownership.md) · [Current runtime paths](data-runtime-ownership.md)

## Evidence required for implementation completion

Hold configured memory, workspace budgets and admitted concurrency fixed. Grow Graph, Source, causal, Receipt and Origin state independently during public and peer traffic, startup, replay, Snapshot, Backup/restore and generation retirement. Prove each applicable resident owner and its peak work stay bounded. Include slow streams, stalled readers, oversized valid rows, cancellation, capacity refusal and uncertain selection. Verify exact outcomes and preserve authenticated visibility. Attribute retained and peak application heap, Tarp/runtime overhead and OS file memory separately. Compare Tarp-only and generic Lantern LRU reuse under the same total budget after functional cutover and old-path removal.

The Lean model checks the stated abstract rules and transitions. Go implementation conformance, actual disk write ordering and process memory measurements require runtime evidence at the corresponding production entry points. Follow the [verification guide](../formal/README.md) and the open implementation Issues.

## Verification

- `Lantern.Contract.unsupported_version_refused` proves unsupported versions cannot enter the transfer authority boundary.
- `Lantern.Contract.public_export_cannot_select` proves public graph export cannot authorize durable selection.
- `Lantern.Contract.peer_selection_requires_replication` proves private selection requires signed peer authority and a replicated profile.
- `Lantern.Contract.rejected_selection_preserves_cut` proves a rejected candidate cannot change the selected cut.
- `Lantern.Composition.released_page_binds_selected_generation` ties fresh read release and its budget to the exact published generation and revision.
- `Lantern.Composition.opening_cannot_admit_fresh_public_read` checks the readiness boundary while physical state is opening.
