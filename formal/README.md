# Verify the Lantern specification

Run the following from `formal/` with the Lean release selected by `lean-toolchain` on `PATH`. The project uses Lean's standard library with no package downloads.

```sh
lake build
lake env lean VerifySpecification.lean
```

`lake build` compiles all Lantern model modules and audits the axioms used by their proofs. The audit admits Lean's standard `propext`, `Classical.choice` and `Quot.sound` foundations. It fails on fresh model axioms, proofs depending on `sorry`, or model modules missing from `Verify.lean`. The second command verifies each [normative specification page](../docs/specification.md). It checks the named theorem references and records a reviewed revision of the prose in `specification.json`. It runs separately so editing a page is checked even when Lake can reuse build outputs.

When changing the normative prose, check its proof references against the revised model and review the corresponding statements together. After review, update that document's entry in `specification.json` with `git hash-object -- <path>` from the repository root. A recorded hash identifies the prose that was reviewed. The Lean proofs apply to the modeled definitions. Runtime conformance, physical recovery and resource measurements remain evidence in the owning Issues.

| Specification | Model |
| --- | --- |
| [Profile, compatibility and transfer](../docs/specification.md) | [Contract](Lantern/Contract.lean) and [publication/read composition](Lantern/Composition.lean) |
| [Graph and mutations](../docs/specification/graph.md) | [Graph](Lantern/Graph.lean) |
| [Reads and queries](../docs/specification/queries.md) | [Query](Lantern/Query.lean) |
| [Durability and resource ownership](../docs/specification/durability.md) | [Durability](Lantern/Durability.lean) |

The [Lean specification workflow](../.github/workflows/lean-specification.yml) verifies the same commands on PRs and integrated `main`. Update the checked archive digest in that workflow whenever changing `lean-toolchain`.
