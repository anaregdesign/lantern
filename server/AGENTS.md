# Server — Agent Instructions

The Lantern Connect server module. See [README.md](README.md) for the package layout,
env-var contract, and observability endpoints; this file is the always-on agent context
for editing server code. Root [../AGENTS.md](../AGENTS.md) covers cross-module
architecture.

Apply the repository's [`v0.*.*` compatibility policy](../CONTRIBUTING.md#versioning--compatibility-pre-v100). Use the simplest correct design and remove compatibility-only Server paths when you encounter them.

## RPC surface is plural-first

[internal/dataruntime/executor.go](internal/dataruntime/executor.go) implements
`Executor`; `service/connect.go` supplies the Connect adapter. Every
read/write/delete has a **singular** and a **plural** form. The plural is the canonical
implementation; the singular forwards a one-element batch to its plural counterpart
(e.g. for `GetVertex`/`GetEdge`, `len(Missing)==1` maps to `codes.NotFound`; for
`DeleteVertex`/`DeleteEdge`, `Existed = resp.GetExisted()[0]`). When you add write
surface, **always implement the plural first and the singular as the facade** — never
duplicate logic.

## Dependency boundary

The server imports `pb/` and `core/` only — **never** the client SDK. If a server test
needs the client (e.g. a full-stack bufconn round-trip), put it in `tests/integration/`
in the root module instead of under `server/`.

## Dependency injection

- [cmd/composition.go](cmd/composition.go) assembles the Server with explicit
  constructor calls. Keep one composition root for normal startup and native
  listener adoption. Preserve the typed certification dependencies and release
  acquired resources in reverse order on startup failure.

- **Providers take the focused sub-config slice they actually need** (e.g.
  `NewListener` takes `NetConfig` plus the private runtime-certification
  marker), not the aggregate `*Config`. Keep that SRP invariant when
  adding providers; only `App`/`main` may hold `*Config` because they observe multiple
  slices. `cmd/commandenv/environment.go` captures the live process input.
  `internal/envconfig/schema.go` owns setting names, parser kinds, defaults, and
  operator descriptions. The same package owns immutable snapshots and per-load
  diagnostics. `internal/config` owns typed operational values and semantic
  validation. `provider.NewConfig` takes explicit input and completes all
  loaders before the unknown-key/strict sweep. Runtime material and private ownership certification
  remain provider/security concerns, including the cache namespace selection.
- `provider.NewServingRuntime` opens the node-owned Tarp database in graph-only
  or receipt mode. Restore the active graph generation, derived indexes, relay
  and origin frontiers, HLC floor and any receipt state before certifying the
  exact runtime and services for network use. Graph-only startup can recover a
  missing directory from its configured private backup. Receipt restart requires
  an existing matching database. Recover a lost receipt volume explicitly using
  an independently witnessed final cut. See [private recovery](../docs/backup.md).
- A recovered `ServingRuntime` owns the graph, origin tracker, log, clock and
  optional ledger. Its `Executor()` accessor returns the same primary and publication
  gate to every caller. Installation binds one private receipt coordinator for all
  operations, its Snapshot source and the shared replication frame limit.
  Reading `ReceiptWholeStateSource()` returns that existing source. Backup
  certification binds that source, and public activation binds the certified
  Executor after authentication setup. A detached capture carries graph and
  ledger data only.

## Tests

Follow the repo-wide 1:1 source↔test pairing (one `xxx_test.go` per `xxx.go`; sub-tests
via `t.Run`, not `xxx_<concern>_test.go` siblings). The service and composition layers are
historically under-tested — add at least a minimal table test alongside any non-trivial
change.
