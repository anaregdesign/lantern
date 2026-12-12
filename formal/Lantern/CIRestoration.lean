import Std

namespace Lantern.CIRestoration

inductive SourceContext where
  | lean | build | lint | proto | vulnerability
  deriving DecidableEq, Repr

def contexts : List SourceContext := [.lean, .build, .lint, .proto, .vulnerability]

def SourceContext.name : SourceContext → String
  | .lean => "Lean specification"
  | .build => "Build & Test"
  | .lint => "Lint"
  | .proto => "Proto (buf)"
  | .vulnerability => "govulncheck"

def SourceContext.workflow : SourceContext → String
  | .lean => ".github/workflows/lean-specification.yml"
  | _ => ".github/workflows/go.yml"

def actionsApp : Nat := 15368

structure CheckKey where
  context : String
  integration : Nat
  deriving DecidableEq, Repr

def SourceContext.key (context : SourceContext) : CheckKey := ⟨context.name, actionsApp⟩

def restoredChecks : List CheckKey := contexts.map SourceContext.key

theorem restored_check_names_are_distinct : restoredChecks.Nodup := by decide

theorem restored_checks_cover_every_source_context (context : SourceContext) :
    context.key ∈ restoredChecks := by
  cases context <;> decide

/-- The revision fields identify complete, independently reviewed policy snapshots.
    The other fields identify the minimum main protection enforced by this audit. -/
structure Protections where
  rulesetId : Nat
  active : Bool
  targetsMain : Bool
  requiresPR : Bool
  blocksForcePush : Bool
  blocksDeletion : Bool
  bypassActors : List Nat
  checksOnBranchCreation : Bool
  requireUpToDate : Bool
  mergeQueueEnabled : Bool
  prPolicyRevision : String
  releasePolicyRevision : String
  selectedEnvironmentPolicyRevision : String
  deriving DecidableEq, Repr

structure Ruleset where
  protections : Protections
  required : List CheckKey
  deriving DecidableEq, Repr

def ProtectedMain (p : Protections) : Prop :=
  p.active = true ∧ p.targetsMain = true ∧ p.requiresPR = true ∧
    p.blocksForcePush = true ∧ p.blocksDeletion = true ∧ p.bypassActors = []

def Restored (before after : Ruleset) : Prop :=
  ProtectedMain after.protections ∧ after.protections = before.protections ∧
    after.required.Nodup ∧ ∀ key, key ∈ after.required ↔ key ∈ restoredChecks

theorem restoration_preserves_protections {before after : Ruleset}
    (restored : Restored before after) : after.protections = before.protections :=
  restored.2.1

theorem restored_ruleset_requires_each_context {before after : Ruleset}
    (restored : Restored before after) (context : SourceContext) :
    context.key ∈ after.required :=
  (restored.2.2.2 _).2 (restored_checks_cover_every_source_context context)

theorem five_check_policy_can_preserve_existing_protections (before : Ruleset)
    (mainProtected : ProtectedMain before.protections) :
    Restored before { before with required := restoredChecks } := by
  exact ⟨mainProtected, rfl, restored_check_names_are_distinct, fun _ => Iff.rfl⟩

inductive Event where
  | pullRequest | mainPush | mergeGroup | manual
  deriving DecidableEq, Repr

/-- The status subject is the revision associated with the effective check in
    GitHub's check report. The source revision is the expected checkout recorded
    for the workflow run. An ordinary PR check may report the PR head while
    actions/checkout uses the synthetic merge revision. -/
structure Candidate where
  subjectRevision : String
  sourceRevision : String
  event : Event
  deriving DecidableEq, Repr

inductive Conclusion where
  | success | failure | cancelled | pending | skipped | neutral
  deriving DecidableEq, Repr

structure CheckRun where
  key : CheckKey
  workflow : String
  candidate : Candidate
  conclusion : Conclusion
  deriving DecidableEq, Repr

def SourceEvent (event : Event) : Prop := event = .pullRequest ∨ event = .mergeGroup

def ExactRunSuccess (candidate : Candidate) (context : SourceContext) (run : CheckRun) : Prop :=
  run.candidate = candidate ∧
    run.key = context.key ∧ run.workflow = context.workflow ∧ run.conclusion = .success

def ExactSuccess (candidate : Candidate) (context : SourceContext) (run : CheckRun) : Prop :=
  SourceEvent candidate.event ∧ ExactRunSuccess candidate context run

/-- The report uses the effective current check run for each context, as resolved
    by GitHub for the candidate, rather than an arbitrary historical success. -/
def ChecksQualified (candidate : Candidate) (runs : SourceContext → Option CheckRun) : Prop :=
  ∀ context, ∃ run, runs context = some run ∧ ExactRunSuccess candidate context run

def CandidateQualified (candidate : Candidate) (runs : SourceContext → Option CheckRun) : Prop :=
  SourceEvent candidate.event ∧ ChecksQualified candidate runs

theorem missing_context_blocks_qualification {candidate : Candidate}
    {runs : SourceContext → Option CheckRun} {context : SourceContext}
    (missing : runs context = none) : ¬ CandidateQualified candidate runs := by
  rintro qualified
  obtain ⟨run, effective, _⟩ := qualified.2 context
  rw [missing] at effective
  cases effective

theorem unsuccessful_context_blocks_qualification {candidate : Candidate}
    {runs : SourceContext → Option CheckRun} {context : SourceContext} {run : CheckRun}
    (effective : runs context = some run) (failed : run.conclusion ≠ .success) :
    ¬ CandidateQualified candidate runs := by
  rintro qualified
  obtain ⟨other, result, success⟩ := qualified.2 context
  rw [effective] at result
  cases Option.some.inj result
  exact failed success.2.2.2

theorem stale_checkout_cannot_qualify {candidate : Candidate} {context : SourceContext}
    {run : CheckRun} (stale : run.candidate.sourceRevision ≠ candidate.sourceRevision) :
    ¬ ExactSuccess candidate context run := by
  intro exactRun
  exact stale (congrArg Candidate.sourceRevision exactRun.2.1)

theorem wrong_publisher_cannot_qualify {candidate : Candidate} {context : SourceContext}
    {run : CheckRun} (wrong : run.key.integration ≠ actionsApp) :
    ¬ ExactSuccess candidate context run := by
  intro exactRun
  exact wrong (congrArg CheckKey.integration exactRun.2.2.1)

theorem manual_run_cannot_qualify {candidate : Candidate} {context : SourceContext}
    {run : CheckRun} (manual : run.candidate.event = .manual) :
    ¬ ExactSuccess candidate context run := by
  intro exactRun
  have event := congrArg Candidate.event exactRun.2.1
  have sourceEvent := exactRun.1
  rw [← event, manual] at sourceEvent
  rcases sourceEvent with h | h <;> cases h

/-- GitHub considers a completed skipped or neutral required check acceptable.
    The audit requires real success from the always-starting selected jobs. -/
def PlatformAccepts (conclusion : Conclusion) : Prop :=
  conclusion = .success ∨ conclusion = .skipped ∨ conclusion = .neutral

theorem skipped_is_platform_accepted_without_qualifying {candidate : Candidate}
    {context : SourceContext} {run : CheckRun} (skipped : run.conclusion = .skipped) :
    PlatformAccepts run.conclusion ∧ ¬ ExactSuccess candidate context run := by
  constructor
  · exact Or.inr (Or.inl skipped)
  · intro exactRun
    have contradiction := exactRun.2.2.2.2
    rw [skipped] at contradiction
    cases contradiction

/-- A selected (and non-exempt) subjob must succeed and any required receipt
    must be verified. The aggregate rejects an unknown classification and an
    unexpected result from an excluded subjob. -/
def AggregateAccepts (selected : Option Bool) (exempt receiptRequired receiptVerified : Bool)
    (conclusion : Conclusion) : Prop :=
  match selected with
  | none => False
  | some flag =>
    if flag && !exempt then
      conclusion = .success ∧ (receiptRequired = true → receiptVerified = true)
    else conclusion = .skipped

theorem skipped_selected_lane_blocks_build (receiptRequired receiptVerified : Bool) :
    ¬ AggregateAccepts (some true) false receiptRequired receiptVerified .skipped := by
  simp [AggregateAccepts]

theorem missing_required_receipt_blocks_build :
    ¬ AggregateAccepts (some true) false true false .success := by
  simp [AggregateAccepts]

theorem configured_source_skip_does_not_observe_configured_time (flag : Bool)
    (accepted : AggregateAccepts (some flag) false true true .skipped) : flag = false := by
  cases flag <;> simp_all [AggregateAccepts]

inductive Lane where
  | windows | functional | configuredSource | fuzz | deployment
  deriving DecidableEq, Repr

def Lane.requiresReceipt : Lane → Bool
  | .functional | .configuredSource => true
  | _ => false

inductive ProbeScope where
  | runtimeBearing | docsOnly
  deriving DecidableEq, Repr

structure ValidationProbe where
  candidate : Candidate
  checkoutTree : String
  scope : ProbeScope
  runs : SourceContext → Option CheckRun
  scopeResult : Conclusion
  modulesResult : Conclusion
  selected : Lane → Option Bool
  outcome : Lane → Conclusion
  sameRunReceiptVerified : Lane → Bool

def ProbeQualified (probe : ValidationProbe) : Prop :=
  probe.candidate.event = .pullRequest ∧ probe.checkoutTree ≠ "" ∧
    CandidateQualified probe.candidate probe.runs ∧
    probe.scopeResult = .success ∧ probe.modulesResult = .success ∧
    ∀ lane, AggregateAccepts (probe.selected lane) (decide (probe.scope = .docsOnly))
      lane.requiresReceipt (probe.sameRunReceiptVerified lane) (probe.outcome lane)

structure IntegratedEvidence where
  candidate : Candidate
  checkoutTree : String
  runs : SourceContext → Option CheckRun

def IntegratedQualified (runtime : ValidationProbe) (integrated : IntegratedEvidence) : Prop :=
  integrated.candidate.event = .mainPush ∧
    integrated.candidate.subjectRevision = integrated.candidate.sourceRevision ∧
    integrated.checkoutTree = runtime.checkoutTree ∧
    ChecksQualified integrated.candidate integrated.runs

/-- Live Go CI handles PR, main push and manual dispatch. Lean additionally
    handles merge_group. Future changes must be verified before enabling a queue. -/
def CurrentWorkflowEmits (context : SourceContext) (event : Event) : Prop :=
  match context, event with
  | .lean, .manual => False
  | .lean, _ => True
  | _, .mergeGroup => False
  | _, _ => True

def QueueCovered (policy : Protections) (emits : SourceContext → Event → Prop) : Prop :=
  policy.mergeQueueEnabled = true → ∀ context, emits context .mergeGroup

theorem current_workflows_do_not_cover_a_merge_queue {policy : Protections}
    (queueEnabled : policy.mergeQueueEnabled = true) :
    ¬ QueueCovered policy CurrentWorkflowEmits := by
  intro coverage
  exact coverage queueEnabled .build

/-- Readback and mergeability observations come from the platform after applying
    the intended policy. All observations identify the same ruleset change. -/
structure EnforcementObservation where
  appliedPolicyRevision : String
  readBackPolicyRevision : String
  readBack : Ruleset
  negativeProbePolicyRevision : String
  missingRequiredBlocked : Option CheckKey
  positiveProbePolicyRevision : String
  positiveProbeCandidate : Candidate
  allRequiredAccepted : Bool
  contributingUpdated : Bool
  inventoryUpdated : Bool

def RestorationComplete (before : Ruleset) (observation : EnforcementObservation)
    (runtime documentation : ValidationProbe) (integrated : IntegratedEvidence)
    (emits : SourceContext → Event → Prop) : Prop :=
  Restored before observation.readBack ∧
    QueueCovered observation.readBack.protections emits ∧
    runtime.scope = .runtimeBearing ∧ documentation.scope = .docsOnly ∧
    runtime.candidate ≠ documentation.candidate ∧
    ProbeQualified runtime ∧ ProbeQualified documentation ∧
    IntegratedQualified runtime integrated ∧
    observation.appliedPolicyRevision ≠ "" ∧
    observation.readBackPolicyRevision = observation.appliedPolicyRevision ∧
    observation.negativeProbePolicyRevision = observation.appliedPolicyRevision ∧
    (∃ context : SourceContext,
      context ≠ .lean ∧ observation.missingRequiredBlocked = some context.key) ∧
    observation.positiveProbePolicyRevision = observation.appliedPolicyRevision ∧
    observation.positiveProbeCandidate = runtime.candidate ∧
    observation.allRequiredAccepted = true ∧
    observation.contributingUpdated = true ∧ observation.inventoryUpdated = true

theorem completion_requires_live_enforcement {before : Ruleset}
    {observation : EnforcementObservation} {runtime documentation : ValidationProbe}
    {integrated : IntegratedEvidence} {emits : SourceContext → Event → Prop}
    (complete : RestorationComplete before observation runtime documentation integrated emits) :
    observation.readBackPolicyRevision = observation.appliedPolicyRevision ∧
      observation.negativeProbePolicyRevision = observation.appliedPolicyRevision ∧
      (∃ context : SourceContext,
        context ≠ .lean ∧ observation.missingRequiredBlocked = some context.key) ∧
      observation.positiveProbePolicyRevision = observation.appliedPolicyRevision ∧
      observation.positiveProbeCandidate = runtime.candidate ∧
      observation.allRequiredAccepted = true := by
  obtain ⟨_, _, _, _, _, _, _, _, _, readBack, negativeRevision, blocked, positiveRevision,
    positiveCandidate, accepted, _, _⟩ := complete
  exact ⟨readBack, negativeRevision, blocked, positiveRevision, positiveCandidate, accepted⟩

theorem green_docs_only_probe_cannot_fill_runtime_slot {before : Ruleset}
    {observation : EnforcementObservation} {runtime documentation : ValidationProbe}
    {integrated : IntegratedEvidence} {emits : SourceContext → Event → Prop}
    (docsOnly : runtime.scope = .docsOnly) :
    ¬ RestorationComplete before observation runtime documentation integrated emits := by
  intro complete
  obtain ⟨_, _, runtimeScope, _⟩ := complete
  rw [docsOnly] at runtimeScope
  cases runtimeScope

theorem completion_binds_integrated_main_to_checked_tree {before : Ruleset}
    {observation : EnforcementObservation} {runtime documentation : ValidationProbe}
    {integrated : IntegratedEvidence} {emits : SourceContext → Event → Prop}
    (complete : RestorationComplete before observation runtime documentation integrated emits) :
    integrated.candidate.event = .mainPush ∧ integrated.checkoutTree = runtime.checkoutTree := by
  obtain ⟨_, _, _, _, _, _, _, integratedQualified, _⟩ := complete
  exact ⟨integratedQualified.1, integratedQualified.2.2.1⟩

private def successRuns (candidate : Candidate) (context : SourceContext) : Option CheckRun :=
  some ⟨context.key, context.workflow, candidate, .success⟩

private theorem success_runs_qualify (candidate : Candidate) :
    ChecksQualified candidate (successRuns candidate) := by
  intro context
  exact ⟨⟨context.key, context.workflow, candidate, .success⟩, rfl, rfl, rfl, rfl, rfl⟩

private def sampleProbe (candidate : Candidate) (scope : ProbeScope) : ValidationProbe :=
  { candidate, checkoutTree := "verified-tree", scope, runs := successRuns candidate
    scopeResult := .success, modulesResult := .success
    selected := fun _ => some (decide (scope = .runtimeBearing))
    outcome := fun _ => if scope = .runtimeBearing then .success else .skipped
    sameRunReceiptVerified := fun _ => true }

private theorem sample_probe_qualifies (candidate : Candidate) (scope : ProbeScope)
    (pullRequest : candidate.event = .pullRequest) : ProbeQualified (sampleProbe candidate scope) := by
  refine ⟨pullRequest, by simp [sampleProbe], ⟨.inl pullRequest, success_runs_qualify candidate⟩,
    rfl, rfl, ?_⟩
  intro lane
  cases scope <;> simp [sampleProbe, AggregateAccepts]

/-- A synthetic trace shows the postconditions are jointly satisfiable under
    the non-queue policy. Its labels are fixtures, not hosted observations. -/
theorem restoration_requirements_are_jointly_satisfiable :
    ∃ before observation runtime documentation integrated,
      RestorationComplete before observation runtime documentation integrated CurrentWorkflowEmits := by
  let before : Ruleset :=
    ⟨⟨1, true, true, true, true, true, [], true, false, false,
      "PR policy", "release policy", "environment policy"⟩, [SourceContext.lean.key]⟩
  let runtime := sampleProbe ⟨"pr-head", "synthetic-merge", .pullRequest⟩ .runtimeBearing
  let documentation := sampleProbe ⟨"docs-head", "docs-merge", .pullRequest⟩ .docsOnly
  let mainCandidate : Candidate := ⟨"integrated-main", "integrated-main", .mainPush⟩
  let integrated : IntegratedEvidence := ⟨mainCandidate, runtime.checkoutTree, successRuns mainCandidate⟩
  let observation : EnforcementObservation :=
    ⟨"new-policy", "new-policy", { before with required := restoredChecks },
      "new-policy", some SourceContext.build.key, "new-policy", runtime.candidate, true, true, true⟩
  refine ⟨before, observation, runtime, documentation, integrated, ?_⟩
  refine ⟨five_check_policy_can_preserve_existing_protections before ?_, ?_, rfl, rfl, ?_,
    sample_probe_qualifies _ _ rfl, sample_probe_qualifies _ _ rfl,
    ⟨rfl, rfl, rfl, success_runs_qualify mainCandidate⟩, by decide, rfl, rfl,
    ⟨.build, by decide, rfl⟩, rfl, rfl, rfl, rfl, rfl⟩
  · exact ⟨rfl, rfl, rfl, rfl, rfl, rfl⟩
  · intro enabled
    change false = true at enabled
    cases enabled
  · decide

/-- Historical observation: PR #2491 had this evaluated head and synthetic
    checkout. The integrated squash commit was a different revision. -/
def cutoverPR : Candidate :=
  ⟨"6a50f31cc4ce788caca4cbe2f9faaa411e51f212",
    "e6056b1bffe533cc2fda5c9b3a531d6ead9a563a", .pullRequest⟩

def integratedRevision : String := "7d04fe0850fa4f3240834daef22194ebb4538a4b"

private def cutoverConclusion : SourceContext → Conclusion
  | .build | .lint => .failure
  | .lean | .proto | .vulnerability => .success

def cutoverRuns (context : SourceContext) : Option CheckRun :=
  some ⟨context.key, context.workflow, cutoverPR, cutoverConclusion context⟩

theorem cutover_has_distinct_head_checkout_and_integration :
    cutoverPR.subjectRevision ≠ cutoverPR.sourceRevision ∧
      cutoverPR.subjectRevision ≠ integratedRevision ∧
      cutoverPR.sourceRevision ≠ integratedRevision := by decide

theorem cutover_pr_is_not_restoration_qualified : ¬ CandidateQualified cutoverPR cutoverRuns := by
  apply unsuccessful_context_blocks_qualification (context := .lint) rfl
  decide

theorem cutover_pr_satisfied_only_the_transition_gate :
    (∃ run, cutoverRuns .lean = some run ∧ ExactSuccess cutoverPR .lean run) ∧
      ¬ CandidateQualified cutoverPR cutoverRuns := by
  exact ⟨⟨⟨SourceContext.lean.key, SourceContext.lean.workflow, cutoverPR, .success⟩,
    rfl, .inl rfl, rfl, rfl, rfl, rfl⟩, cutover_pr_is_not_restoration_qualified⟩

theorem cutover_checkout_cannot_qualify_new_source {candidate : Candidate} {context : SourceContext}
    {run : CheckRun} (observed : cutoverRuns context = some run)
    (newSource : cutoverPR.sourceRevision ≠ candidate.sourceRevision) :
    ¬ ExactSuccess candidate context run := by
  have record := Option.some.inj observed
  subst run
  exact stale_checkout_cannot_qualify newSource

end Lantern.CIRestoration
