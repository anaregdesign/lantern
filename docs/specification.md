# Lantern GraphStore specification

Lantern stores typed values under ordered string keys and relates them with directed, weighted Edges. Vertex and Source lifetimes, graph queries and durable recovery are part of that contract. This document and its linked specification pages define the target of [#2415](https://github.com/anaregdesign/lantern/issues/2415) and [#2416](https://github.com/anaregdesign/lantern/issues/2416). Source, examples and earlier design documents describe particular implementations or experiments. Resolve any conflict with the target here and track the implementation gap in the owning Issue. [#2488](https://github.com/anaregdesign/lantern/issues/2488) tracks the specification and its proof gate.

## Profile and authority

- The production Server runs against a node-owned durable GraphStore. A single-node deployment has no peer workflow. A replicated deployment uses the same logical Graph contract and moves certified state over the private, authenticated, signed-membership peer plane. An explicit memory-only Core backend is suitable for embedded use and tests. Production readiness requires durable recovery.
- A deployment binds one namespace format and authentication profile when it opens its state. In OFF mode, the Server exposes the configured data surface without user authentication. In OIDC mode, every protected operation uses an admitted identity, current policy, and its authorized logical scope. Peers use private workload authority in both modes. Internal system state stays outside the public keyspace, queries, Backup and change feed. Policy provisioning and management retain their own contract in [ADR 0012](decisions/0012-oidc-prefix-rbac.md).
- GraphOnly operation omits the Receipt ledger. Receipt-enabled operation binds the ledger, current epoch and clock, and qualified status and transfer capabilities. SDKs own request identity, dispatch, deadlines and retry behavior. The Server owns the authoritative Original for every accepted Receipt operation. Transport compatibility with Connect, gRPC and gRPC-Web follows the current shared Protobuf schema.
- Every Server with a native data peer listener requires a D4-enrolled native Graph, its independent custody checkpoint and the active certificate for its configured workload. This applies to both durability profiles and all cohort sizes. Ordinary peer startup opens the exact existing state and its custody before binding listeners. Follow the [native peer startup contract](specification/ha.md#node-recovery-and-destructive-loss).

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

## Storage engine and application authority

Tarp is a general-purpose storage engine. Its contract is byte keys and opaque byte values, ordered access and bounded read pins, atomic batches, durability and physical recovery, storage-level caching and compaction, capacity errors, and native storage images. Tarp may enforce its storage format and engine invariants. Tarp treats Lantern’s data, including manifest and witness bytes, as opaque. All Lantern application features and business logic live in Lantern. Neither the Tarp API nor its engine format may carry Lantern-specific operations or rules. This prohibition also applies to callbacks, plugins, configuration and background jobs that execute Lantern rules inside the engine.

Lantern owns the row schema, namespaces, serialization and format versions, the interpretation of stored data, and every decision that produces or consumes an engine operation. This includes Graph and Source semantics, TTL and causal expiration, Search and ranking, authorization and identity, Receipt and Original outcomes, Origin/Relay and replication, generation selection and lifecycle policy, and recovery or disclosure authority. Lantern computes expired rows and retention eligibility from its own trusted inputs and submits explicit storage updates. Engine checkpoint and compaction preserve the current committed key/value view and the views guaranteed by outstanding pins. Tarp may reclaim physical space under its generic engine rules. The same boundary applies during startup, transfer, maintenance and recovery.

| Workflow | Tarp owns | Lantern owns |
| --- | --- | --- |
| Data and expiry | Byte-key ordering, point and range reads, read pins, and durable atomic edits | Vertex and Edge identity, values, Sources, TTL, causal floors, indexes, and exact query and ranking results |
| Publication and history | Commit outcome, physical revision, and storage errors | Authority, atomic application envelopes, exact Receipt and Original, Origin and Relay advancement, signed replication, and public change cursors |
| Recovery and retention | Engine format, physical image integrity, and compaction that preserves committed and pinned views | Application schemas and witnesses, signed Snapshot and Backup eligibility, selection of the application cut, and the retirement of application rows |
| Resources | Engine cache and physical I/O, capacity and recovery mechanisms | Admission, aggregate work budgets, decoded and derived caches, and the release of application ownership |

Tarp's engine behavior is independent of Lantern's application clock, Principals, policy, and peer state. Its cache and compaction can change physical layout and cost. A Vertex's public liveness can change at its exact deadline while the same bytes remain on disk. Only a Lantern-issued edit can remove the committed TTL row. The same separation applies to retention of Receipts and replication history.

Lantern certifies the application cut from exact storage evidence and its own checks before serving it. A Tarp commit, snapshot, native image or cache hit carries only the storage evidence of that operation. It supplies no authority to serve an application result, restore an identity or advance an Origin. Physical cache admission and eviction belong to Tarp. Decoding, derived cache admission, validity, release and cross-workflow budgets belong to Lantern. Apply the same total memory budget when comparing the two cache layers.

Implement application-specific behavior in Lantern using published generic Tarp primitives. Keep application guards in the Lantern adapter, including checks made immediately before selection. Pass the resulting generic batch to Tarp. Keep Tarp usable without Lantern types, policy callbacks, workload constants or release dependencies. Audit the adapter inputs, dependency direction and normal production entry points. Exercise matching physical commits with distinct application authority, and a verified physical reopen that lacks the required Lantern cut evidence, to verify that the application owns the final admission decision.

When Lantern needs a new Tarp primitive, specify its inputs, outputs, limits and failure semantics entirely in storage terms and qualify it with arbitrary opaque records. Lantern translates the typed storage outcome into its own refusal, publication or recovery decision using the evidence for the exact application cut. Engine-internal write phases can identify a fault during qualification and help the adapter verify storage workspace cleanup. Release of an application cut requires Lantern's own validation and authorization.

For a staged batch, Lantern coalesces edits by their final key and resolves redundant deletes against the same pinned predecessor used for admission. The native input can replay the resulting opaque edits without consulting Graph state, publication policy or time. The plan keeps only bounded planning state and preserves the effective byte and entry checks. A refused plan leaves the predecessor selected.

For native Backup, Lantern acquires a read pin and prepares the native image from the same committed user sequence. Lantern reads its witness from the pin and drives the engine copy as a separate generic operation. Lantern publishes a catalog point only after verifying that the copied image and the witness refer to the paired sequence. A copied image alone grants no Backup catalog or restore authority.

## Transfer boundaries and version cutover

Public `BackupSnapshot` exports one authorized, pinned logical graph view with its time and scope. Values admissible at public ingress can be imported with ordinary authorized graph operations. A folded Edge export can contain a nonfinite weight. Public Put and Add refuse that input. Export grants no authority over durable node identity, membership, Relay/Origin proof, Receipt epochs or generation selection. Private Snapshot transfer uses current authenticated membership, verified identity and content, and a certified same-responder tail. Local physical restore uses the operator's verified image and the bound application witness. Restore or install keeps its destination unselected until it verifies the complete candidate.

Each durability format, wire operation and cursor has one supported current contract. Unknown, malformed, mismatched or replaced encodings fail closed before selecting durable state. An incompatible upgrade may require a fresh destination and an explicit transfer or restore workflow. The opener never silently reinterprets or initializes the incompatible directory. Preserve the current format's recovery checks and definite-versus-uncertain outcome distinctions when deleting compatibility code.

Remove the dense durable Graph/Source/Receipt mirrors and whole-history transfer builders after the supported production and recovery routes use ordered Tarp reads, bounded plans or verified streaming. Remove independent Graph-first publishers and obsolete cursor, row, archive, and peer protocol readers as their callers move to the contract above. Keep an old read pin and an accepted Original alive until their own release and settlement conditions hold. Retain historical measurements with their source and original status. [Current inventory](durable-memory-ownership.md) · [Current runtime paths](data-runtime-ownership.md)

## Evidence required for implementation completion

Hold configured memory, workspace budgets and admitted concurrency fixed. Grow Graph, Source, causal, Receipt and Origin state independently during public and peer traffic, startup, replay, Snapshot, Backup/restore and generation retirement. Prove each applicable resident owner and its peak work stay bounded. Include slow streams, stalled readers, oversized valid rows, cancellation, capacity refusal and uncertain selection. Verify exact outcomes and preserve authenticated visibility. Attribute retained and peak application heap, Tarp/runtime overhead and OS file memory separately. Compare Tarp-only and generic Lantern LRU reuse under the same total budget after functional cutover and old-path removal.

Grow these state owners together under the same limits. Exercise public serving and a retained predecessor read pin during signed Snapshot installation and continuation replay, then verify cold reopen, Backup and restore of the witnessed cut. Measure overlapping ownership directly. Measurements obtained by scaling one owner at a time cover the individual paths.

The Lean model checks the stated abstract rules and transitions. Go implementation conformance, actual disk write ordering and process memory measurements require runtime evidence at the corresponding production entry points. The production cutover evidence is recorded in [#2415](https://github.com/anaregdesign/lantern/issues/2415) and [#2416](https://github.com/anaregdesign/lantern/issues/2416). Apply the [capacity follow-up acceptance](follow-up-acceptance.md#2412-capacity-and-performance) to any expanded claim.

## Verification

- `Lantern.Contract.unsupported_version_refused` proves unsupported versions cannot enter the transfer authority boundary.
- `Lantern.Contract.public_export_cannot_select` proves public graph export cannot authorize durable selection.
- `Lantern.Contract.peer_selection_requires_replication` proves private selection requires signed peer authority and a replicated profile.
- `Lantern.Contract.rejected_selection_preserves_cut` proves a rejected candidate cannot change the selected cut.
- `Lantern.Composition.released_page_binds_selected_generation` ties fresh read release and its budget to the exact published generation and revision.
- `Lantern.Composition.opening_cannot_admit_fresh_public_read` checks the readiness boundary while physical state is opening.
- `Lantern.Storage.same_opaque_operations_produce_same_storage_observations` checks the storage interface's independence from application state.
- `Lantern.Storage.sealed_writes_preserve_exact_pinned_effect` and `Lantern.Storage.sealed_writes_restaging_matches_same_cut` verify the logical effects of omitting redundant final deletes and the exact edit sequence on restaging with the same key presence.
- `Lantern.Storage.staged_count_prefix_is_bounded` and `Lantern.Storage.staged_count_prefix_keeps_every_admissible_edit` bound the entries needed to identify the first count refusal and keep every admissible edit.
- `Lantern.Storage.maintenance_preserves_application_input` derives preservation through any sequence of engine checkpoints and compactions from the engine's key/value preservation contract.
- `Lantern.Composition.expiry_changes_logical_visibility_without_removing_storage_row` proves that a decoded Vertex stops being live at its deadline even when engine maintenance preserves the exact bytes in its pinned cut.
- `Lantern.Storage.same_committed_cut_can_release_differently`, `Lantern.Storage.selected_write_requires_exact_lantern_evidence` and `Lantern.Storage.lantern_policy_preserves_physical_step` check application admission on a selected opaque storage result.
- `Lantern.Storage.uncommitted_write_cannot_release_revision` proves that refusal and indeterminacy cannot release a candidate revision regardless of the application's admission checks.
- `Lantern.Storage.physical_commit_cannot_grant_application_authority` and `Lantern.Storage.physical_image_cannot_certify_application_reopen` require Lantern's certification before release or restored readiness.
- `Lantern.Storage.backup_selection_requires_matching_pinned_cut` requires both the verified native image and the Lantern witness to bind the original pinned user sequence.
