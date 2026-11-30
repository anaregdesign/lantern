# Lantern — Copilot instructions

Lantern is a graph KVS (`key-vertex-store`) that stores vertices and edges in a
node-local Tarp database. It serves Connect/HTTP-2, gRPC and gRPC-Web on the
same h2c socket. Vertices and edge contributions can expire by TTL. The repo is a monorepo: a multi-module Go
workspace (`go.work`), a pure-Dart SDK (`sdks/dart/`), a native Rust crate
(`sdks/rust/`), and standalone TypeScript packages, with every non-Go package
**outside** `go.work`.

`AGENTS.md` is the full agent guide and `CONTRIBUTING.md` is the release/CI/maintenance
contract. This file is the short, always-on subset — when it and `AGENTS.md` overlap,
they must not conflict.

**No backward compatibility during `v0.*.*`.** Choose the simplest correct
design. Remove compatibility-only code when you encounter it and update
current in-repo consumers with the change. See
[Versioning & compatibility](../CONTRIBUTING.md#versioning--compatibility-pre-v100).

## Never hand-edit generated code

- `pb/**` — protobuf messages + Connect-Go stubs. Regenerate with `go generate ./...`
  (runs `buf generate`; **never** pass `--clean`).
- `docs/env.md` — environment variable reference. Regenerate with `make envdoc`.
- `sdks/dart/lib/src/gen/**` — Dart Protobuf + Connect stubs. Regenerate with
  `sdks/dart/scripts/codegen.sh` (which cleans only that generated directory).
- `sdks/rust/src/generated/**` — private Tonic/Prost stubs. Regenerate from
  `sdks/rust/` with pinned `cargo xtask codegen`, never at library build time.

## Architecture invariants

- **Minimize external dependencies.** Lantern is the database; Server auth
  uses native storage/replication/persistence, never PostgreSQL. ADR 0012 plans
  `sys:` metadata and physical `data:` keys behind public logical keys; the
  boundary is not yet qualified and does not itself prove policy freshness.
  The Dart SDK SQLite route, including `offline_sqlite`, is approved.

- **The RPC surface is plural-first.** Every read/write/delete has a singular and a
  plural form; the plural is the canonical implementation and the singular forwards a
  one-element batch to it. When adding write surface, implement the plural first and
  the singular as a thin facade — never duplicate logic.
- **Dependency direction is a DAG — no back edges.** `pb` and `core` are leaves.
  `sdks/go` imports `pb` only (never `core`/`server`). `server` imports `pb` and `core`
  only (**never** the client SDK). The root module (cli + tests/integration) is the only
  place that depends on everything. Cross-module Go integration tests live in
  `tests/integration/`, not under the producing package; standalone Node real-wire
  tests live in `sdks/node/test/` per `CONTRIBUTING.md`.
- **Server DI uses explicit constructors.** Update [the composition root](../server/cmd/composition.go)
  when provider dependencies change. Preserve typed certification and reverse-order cleanup.
- **Rust is standalone.** `sdks/rust/` is a Cargo crate outside `go.work`,
  and its edition-2024 private module is `generated` (`gen` is reserved).
  No generated gRPC service clients are exported from the crate root.
- **SDK value accessors are free functions, not methods**: `Kind(v)`, `IntValue(v)`,
  `StringValue(v)`, etc. `client.Vertex`/`client.Edge` are true aliases of the `pb`
  types (one `Vertex` type, no boundary casts). Adding a value type updates three sites
  in `sdks/go/value.go`.

## Go conventions

- **1:1 source↔test pairing.** Each `xxx.go` has at most one `xxx_test.go` in the same
  package. Do **not** add `xxx_<concern>_test.go` siblings — extend the existing
  `xxx_test.go` with sub-tests (`t.Run(...)`). The only permitted extra is
  `xxx_external_test.go` (black-box, package `xxx_test`). Cross-cutting suites touching
  ≥3 sources use `_gate_test.go`; shared test helpers live in `helpers_test.go`.
- Put a new dependency in the module that actually imports it, then run `go mod tidy`
  in every affected module (workspace `replace`s don't propagate `go.sum`).
- The Go toolchain version is whatever each `go.mod` and the CI workflows pin — read it
  there, never assume or hard-code a number.

## Workflow (hard rules)

- Write GitHub Issue titles, bodies, comments and updates in English.

- Use an existing GitHub Issue to define the outcome. Keep related cleanup and
  review fixes in the same PR. Open a separate Issue for independently tracked
  work. One PR can close multiple related Issues.
- Track the exits each epic schedules and link blockers when they change.
- Choose local checks for changed behavior and affected consumers. Reuse passing
  results while their inputs and assumptions hold. Review the affected boundaries
  and record commands and outcomes in the PR. Reserve formal source, artifact and
  log evidence for the qualification that requires it.
- **PR titles must be Conventional Commits** (`feat`/`fix`/`docs`/`chore`/`ci`/
  `refactor`/`perf`/`test`/`build`/`revert`); a required check rejects others.
- Follow the [local validation guidance](../CONTRIBUTING.md#local-checks-before-push)
  when choosing the affected runner, testing an executable check, or planning a
  full qualification.
- **Dart releases are independent.** `sdks/dart/vX.Y.Z` must match
  `sdks/dart/pubspec.yaml` and `CHANGELOG.md`; the tag workflow runs Dart plus
  Android/iOS gates, publishes `lantern_client` through pub.dev OIDC, and only then
  creates an exact-title GitHub Release. Never store a pub token.
- **Rust releases are independent.** `sdks/rust/vX.Y.Z` must match
  `sdks/rust/Cargo.toml` and `CHANGELOG.md`. The first crates.io publish is
  owner-held after archive verification; later versions use protected OIDC.
  Verify the registry archive before the exact-title GitHub Release.
  Never store a registry token.
- Wait for all required CI checks before merging; never use `--admin`/`--no-verify`.
  Merge with `--squash --delete-branch`. Never push to `main` directly.

## Admin SPA (`admin/`)

A separate Bun + React Router + Fluent UI v9 + Sigma.js stack — see `admin/AGENTS.md`.
When editing admin code, follow the vendored `react-router-app-architecture` skill.
