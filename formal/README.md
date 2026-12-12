# Verify the Lantern specification

Run the following from `formal/` with the Lean release selected by `lean-toolchain` on `PATH`. The project uses Lean's standard library with no package downloads.

```sh
lake build
lake env lean VerifySpecification.lean
```

`lake build` compiles all Lantern model modules and audits the axioms used by their proofs. The audit admits Lean's standard `propext`, `Classical.choice` and `Quot.sound` foundations. It fails on fresh model axioms, proofs depending on `sorry`, or model modules missing from `Verify.lean`. The second command verifies each [normative specification page](../docs/specification.md). It checks the named theorem references and records a reviewed revision of the prose in `specification.json`. It runs separately so editing a page is checked even when Lake can reuse build outputs.

When changing the normative prose, check its proof references against the revised model and review the corresponding statements together. After review, update that document's entry in `specification.json` with `git hash-object -- <path>` from the repository root. A recorded hash identifies the prose that was reviewed. The Lean proofs apply to the modeled definitions. Runtime conformance, physical recovery and resource measurements remain evidence in the owning Issues.

[Implementation.lean](Lantern/Implementation.lean) verifies the remaining scope for
[#2415](https://github.com/anaregdesign/lantern/issues/2415) and
[#2416](https://github.com/anaregdesign/lantern/issues/2416). The proof assigns
each requirement to one accountable package and checks prerequisite order.
The documentation gate checks the implementation map against the normative headings.
A package closes on an assembled candidate only when its applicable production
evidence and prerequisites pass on that candidate's exact source tree. The
evidence kind distinguishes wire behavior, interruption and restart, physical
capacity, fixed-budget scaling, signed partition recovery, configured authority,
measured service limits and equal-budget cache comparison.
The model consumes reviewed evidence records. It does not certify a Go binary,
the environment or the result encoded in a linked report.

[CapacityFollowup.lean](Lantern/CapacityFollowup.lean) and
[CIRestoration.lean](Lantern/CIRestoration.lean) model the
[follow-up acceptance](../docs/follow-up-acceptance.md) for
[#2412](https://github.com/anaregdesign/lantern/issues/2412) and
[#2489](https://github.com/anaregdesign/lantern/issues/2489).
`VerifySpecification.lean` also checks the follow-up page's proof references
and reviewed hash. The follow-up proofs use reviewed benchmark, check and
ruleset records. Collect those records from the actual runs and live ruleset
before closing either Issue.

| Specification | Model |
| --- | --- |
| [Profile, compatibility and transfer](../docs/specification.md) | [Contract](Lantern/Contract.lean) and [publication/read composition](Lantern/Composition.lean) |
| [Storage engine and application authority](../docs/specification.md#storage-engine-and-application-authority) | [Storage](Lantern/Storage.lean) |
| [Graph and mutations](../docs/specification/graph.md) | [Graph](Lantern/Graph.lean) |
| [Reads and queries](../docs/specification/queries.md) | [Query](Lantern/Query.lean) |
| [Durability and resource ownership](../docs/specification/durability.md) | [Durability](Lantern/Durability.lean) |
| [High availability](../docs/specification/ha.md) | [HA](Lantern/HA.lean) and [Membership](Lantern/HA/Membership.lean) |
| [Authentication and authorization](../docs/specification/security.md) | [Security](Lantern/Security.lean) |
| [External service behavior](../docs/specification/service.md) | [Service](Lantern/Service.lean) |

The [Lean specification workflow](../.github/workflows/lean-specification.yml) verifies the same commands on PRs and integrated `main`. Update the checked archive digest in that workflow whenever changing `lean-toolchain`.
