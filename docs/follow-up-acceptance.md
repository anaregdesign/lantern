# GraphStore follow-up acceptance

## #2412 capacity and performance

[#2412](https://github.com/anaregdesign/lantern/issues/2412) expands the measured
operating envelope and reduces measured resource costs. The
[GraphStore contract](specification.md) governs supported behavior.
[Cutover qualification](https://github.com/anaregdesign/lantern/pull/2491)
establishes the scope of its fixed-budget, recovery and cache evidence.
Keep correctness findings in the owning Graph, Receipt, WAL, Search, Snapshot,
or authority path and treat confirmed regressions in supported behavior as
release blockers.

| Work | Trigger and acceptance |
| --- | --- |
| Resident metadata | Measure connected 4,096- and 32,768-Vertex graphs at matched offered load, degree rule, Source skew, in-flight work, admission and cache limits. State whether the hot set or whole corpus is measured. Attribute retained bytes to Vertex and Edge descriptors, dictionary, topology and deadline owners. Report steady application heap and bytes per stored Vertex/Edge, peak application scratch, Tarp/runtime memory, RSS, cgroup anon/file/slab and foreground p99. Cover startup, write bursts, WAL repair, TTL GC, generation selection and Full reopen. Choose optimizations from measured owners. Any cache comparison keeps the total memory budget equal. |
| Concurrent mutations and signed Snapshot | Run the named conflict or restore shape against the current implementation. Extend concurrency only where repair waits or safe refusals breach a declared workload limit. Exercise the affected ordinary mutation (Vertex/Edge Put, Delete, Reset or prefix operation), signed Snapshot install, or restore at its normal entry point. Verify the exact accepted write and Receipt/Original bytes, the Search epoch, the previous Backup and pinned view, the original responder's relay continuation, and refusal, repair and Full reopen. Preserve the selected cut while ownership is unresolved. |
| Single-partition envelope | Bind the claim to the Graph cardinalities, degree and Source skew, causal history, Search corpus, Receipt/relay rates and retention, maintenance, concurrency and disk use. Reuse the pinned durable Tarp control. Add 32,768 Vertices at 200 offered RPC/s, sustained compaction, or joint Graph/Search/Receipt/HA only for a named workload. For 131,072 Vertices, preflight live data, retained pins, staging, Backup, Lantern scratch, generic engine verification/rebuild and pending repair on each shared physical volume before execution. The reference profile limits simultaneous usable-volume occupancy to 80%, uses eight CPUs and an 8 GiB cgroup with zero swap, and caps measured cgroup peak at 6 GiB at larger adopted points. |
| Routing and physical media | Continue whole-graph replicas in the measured envelope. Start routing design only when a named independently routable workload exceeds the measured single-partition envelope. Specify partition identity and routing epochs, write/Receipt ownership, authorization, failover and any cross-partition operation before promising it. Physical cold-media claims need distinct recorded media with cold host/device conditions and measured physical I/O. The 300M-Vertex example supplies sizing inputs. |

Before expanding an operating point, record the exact baseline and candidate
source trees and artifacts, pinned Tarp configuration, host, resource and
concurrency budgets, workload, sample sizes, windows, numeric limits and
independent outcome oracle. For a newly scored point, require at least three
fresh matched pairs, exact outcomes and Full reopen. Keep prior failed,
refused and incomplete runs with their original scope and verdicts. Record
each logical-call outcome, correct goodput and p99 per required producer
and window, according to the [measurement contract](specification/service.md#performance-and-measurement).
Judge each applicable absolute and comparison limit. Bind any evidence reuse
to identical scope and reviewed applicability of the exact software paths,
artifact, budget and host. Rerun affected paths before applying older results
to a new production claim.

The [historical envelope](https://github.com/anaregdesign/lantern/issues/2274#first-approved-operating-envelope)
records 4,096 Vertices at 200 offered RPC/s, 32,768 at 80 with disk Search,
and separate native Snapshot and Receipt/HA profiles. Keep each tied to its
tested source, hardware and workload. The 32,768/200 pilot retains its original
disposition. Independently grown resource owners demonstrate independent paths.
A joint claim requires a simultaneous workload, including the applicable
serving and recovery overlap. Record a disposition for every goal. A
conditional goal may be deferred after a scoped assessment records its trigger,
the evidence that it is absent and when to reassess it.

Lantern owns graph, Receipt, policy and workload decisions, application budgets,
and the acceptance of a recovered cut. Tarp provides byte storage, atomic
durability, ordered access, generic caching, compaction and recovery primitives.
An upstream engine result can establish its own physical storage premise.
Verify the Lantern behavior at the normal application entry point. See the
[storage boundary](specification.md#storage-engine-and-application-authority).

## #2489 required CI checks

[#2489](https://github.com/anaregdesign/lantern/issues/2489) restores five
required contexts on the effective `main` ruleset. Keep the existing PR rule,
history and deletion protections, bypass policy and check source.

1. Resolve or classify each advisory failure and obtain passing evidence on a
   runtime-bearing PR for the exact restoration candidate. Bind the result to
   the GitHub Actions workflow event, actual checked-out commit/tree and the
   same-run qualification receipts. Compare the PR merge candidate with the
   landed tree and verify the separate post-integration run. Preserve selected
   configured-source and functional qualification, release/tag and environment
   gates. A docs-only or manually dispatched green run covers its own scope.
2. Confirm GitHub Actions reports `Lean specification`, `Build & Test`,
   `Lint`, `Proto (buf)` and `govulncheck` both for runtime-bearing
   and docs-only PRs. Confirm that the always-reporting aggregate fails on any
   selected failing, skipped or incomplete lane and requires the appropriate
   same-run receipt. Check-scoped steps may omit work only when the reviewed
   classifier selects a different scope. GitHub can accept a skipped or neutral
   status for branch eligibility, so verify actual selected work separately.
   If a merge queue is adopted, every required workflow needs the merge-group
   event before the queue becomes required. See
   [GitHub's required check behavior](https://docs.github.com/en/pull-requests/how-tos/merge-and-close-pull-requests/troubleshooting-required-status-checks)
   and the [Go aggregate](../.github/workflows/go.yml).
3. Update the required contexts on the active `protect-main` ruleset, bind
   each to the observed Actions app, and read back the effective branch rules.
   Verify through PR checks that a missing or failed required context blocks a
   merge and that the expected contexts remove the check-related blocker once
   they pass. Verify PR, force-push, deletion and bypass settings against the
   pre-change rules. Update the [contribution policy](../CONTRIBUTING.md) and
   [CI inventory](ci-inventory.md) after verification.

At the audit baseline, `main` is `7d04fe0850fa4f3240834daef22194ebb4538a4b`
and ruleset `17191377` requires only `Lean specification` from Actions app
`15368`. The PR head was `6a50f31cc4ce788caca4cbe2f9faaa411e51f212` and
the hosted Go job checked out synthetic merge `e6056b1bffe533cc2fda5c9b3a531d6ead9a563a`.
PR #2491 reports Lean, Proto and govulncheck success. Its Lint failed
on unchecked errors and a staticcheck finding. Its aggregate Build & Test
failed, including Server and real-wire integration tests and core coverage of
83.4% against the 84% floor. Classify failures around certified durable
projections, D4 startup, Receipt Original resource provenance and Snapshot
continuation against the current contract before deciding whether the runtime,
fixture or coverage needs repair.
[PR aggregate](https://github.com/anaregdesign/lantern/actions/runs/48897682023/job/150396431312) ·
[Modules and coverage](https://github.com/anaregdesign/lantern/actions/runs/48897682023/job/150381359348) ·
[PR Lint](https://github.com/anaregdesign/lantern/actions/runs/48897682023/job/150381359329) ·
[Integrated Go run](https://github.com/anaregdesign/lantern/actions/runs/48902540243) ·
[Integrated Lean result](https://github.com/anaregdesign/lantern/actions/runs/48902540278/job/150396981215)

## Separate Security persistence decision

The [Security disposition in #2415](https://github.com/anaregdesign/lantern/issues/2415#security-design-disposition)
and [ownership review in #2416](https://github.com/anaregdesign/lantern/issues/2416#security-boundaries-and-separate-persistence-design)
refer to a decision heading absent from the current #2415 body.
[#2492](https://github.com/anaregdesign/lantern/issues/2492) records the
deferred decision. Start that work when a supported current-source workload
demonstrates that Security state or recovery exceeds its declared resource
limits, or an approved contract change requires a new persistence model.
The Server Security owner would specify selective durable access, current and
retiring policy, revocation lineage, Original outcomes, quorum, trusted time,
custody, and fail-closed recovery before implementation. Preserve qualification
of the [existing Security contract](specification/security.md#security-evidence)
and treat confirmed regressions under that contract as corrective work.

## Verification

- `Lantern.CapacityFollowup.qualification_requires_fresh_matched_pairs` and `Lantern.CapacityFollowup.historical_32k_profile_cannot_bind_200_rpc` check the conditions for expanding a measured operating point.
- `Lantern.CapacityFollowup.qualification_criteria_admit_fresh_measured_campaign` gives a synthetic set of matched observations that meets the acceptance criteria.
- `Lantern.CapacityFollowup.unresolved_regression_cannot_expand_envelope` prevents an unresolved comparison regression from qualifying an expanded envelope.
- `Lantern.CapacityFollowup.reuse_review_cannot_extend_measured_scope`, `Lantern.CapacityFollowup.unevaluated_need_cannot_defer_goal` and `Lantern.CapacityFollowup.supported_regression_cannot_be_deferred_as_expansion` check review, deferral and corrective-work boundaries.
- `Lantern.CapacityFollowup.missing_lifecycle_measurement_prevents_metadata_qualification` checks measurement coverage across lifecycle phases.
- `Lantern.CapacityFollowup.added_lantern_cache_at_unchanged_tarp_budget_is_not_equal_total` checks the combined budget when increasing decoded-cache capacity with other allowances fixed.
- `Lantern.CapacityFollowup.simultaneous_preflight_preserves_disk_headroom` and `Lantern.CapacityFollowup.per_component_fit_can_exceed_shared_volume` model overlapping disk occupancy.
- `Lantern.CapacityFollowup.unresolved_overlap_cannot_publish_independently` and `Lantern.CapacityFollowup.engine_reopen_without_application_cut_cannot_enable_overlap` require resolved Lantern authority for an overlapping publication claim.
- `Lantern.CapacityFollowup.sizing_example_does_not_authorize_routing` and `Lantern.CapacityFollowup.virtual_cold_read_cannot_qualify_physical_media` check the triggers for routing and physical-media scope.
- `Lantern.CIRestoration.restored_ruleset_requires_each_context` and `Lantern.CIRestoration.restoration_preserves_protections` check the required contexts and preservation of other protections.
- `Lantern.CIRestoration.stale_checkout_cannot_qualify`, `Lantern.CIRestoration.skipped_selected_lane_blocks_build` and `Lantern.CIRestoration.missing_required_receipt_blocks_build` check the binding of run evidence to source and selected validation.
- `Lantern.CIRestoration.skipped_is_platform_accepted_without_qualifying` and `Lantern.CIRestoration.current_workflows_do_not_cover_a_merge_queue` distinguish GitHub's eligibility and event behavior from project qualification.
- `Lantern.CIRestoration.green_docs_only_probe_cannot_fill_runtime_slot` and `Lantern.CIRestoration.completion_binds_integrated_main_to_checked_tree` check the separate runtime and post-integration evidence.
- `Lantern.CIRestoration.restoration_requirements_are_jointly_satisfiable` gives a synthetic restoration with matching candidate, ruleset and enforcement observations.
- `Lantern.CIRestoration.cutover_pr_is_not_restoration_qualified` confirms that the recorded cutover PR outcome fails the proposed restoration gate.
- `Lantern.CIRestoration.completion_requires_live_enforcement` requires reviewed observations of the enforced ruleset in addition to the model.
