import Lantern.Contract
import Lantern.Storage

namespace Lantern.CapacityFollowup

/-- Capacity claims bind every dimension meant to vary independently. The
schedule identifies the RPC mix and overlap with maintenance and recovery.
The limits identify the frozen resource and per-operation acceptance bounds. -/
structure Scope where
  workload : String
  environment : String
  schedule : String
  limits : String
  vertices : Nat
  edges : Nat
  sources : Nat
  maxDegree : Nat
  maxSourceBucket : Nat
  causalRows : Nat
  receiptRows : Nat
  relayRows : Nat
  searchRows : Nat
  offeredPerSecond : Nat
  deriving DecidableEq

/-- These are simultaneously retained, non-duplicated physical bytes.
Held obsolete generations and compaction may coexist with the next stage. -/
structure DiskUse where
  serving : Nat
  staged : Nat
  heldObsolete : Nat
  backup : Nat
  maintenanceScratch : Nat

def DiskUse.total (use : DiskUse) : Nat :=
  use.serving + use.staged + use.heldObsolete + use.backup + use.maintenanceScratch

def fitsReferenceVolume (usable : Nat) (use : DiskUse) : Prop :=
  0 < usable ∧ 5 * use.total ≤ 4 * usable

theorem simultaneous_preflight_preserves_disk_headroom (usable : Nat) (use : DiskUse)
    (fits : fitsReferenceVolume usable use) : use.total + usable / 5 ≤ usable := by
  have bound := fits.2
  omega

theorem per_component_fit_can_exceed_shared_volume :
    (let usable := 100
     let use : DiskUse := ⟨25, 25, 25, 25, 25⟩
     use.serving ≤ usable ∧ use.staged ≤ usable ∧ use.heldObsolete ≤ usable ∧
       use.backup ≤ usable ∧ use.maintenanceScratch ≤ usable ∧ ¬ fitsReferenceVolume usable use) := by
  simp [fitsReferenceVolume, DiskUse.total]

inductive Order where
  | controlFirst
  | candidateFirst
  deriving DecidableEq

/-- A reviewed cell binds provenance and observations, rather than inferring
an exact reopen from a warm in-process check or an exact RPC from goodput. -/
structure Cell where
  scope : Scope
  build : String
  runId : String
  volumeId : String
  exactOracles : Bool
  fullReopen : Bool
  withinAcceptanceLimits : Bool

structure MatchedPair where
  order : Order
  control : Cell
  candidate : Cell

def matchesCell (scope : Scope) (build : String) (cell : Cell) : Prop :=
  cell.scope = scope ∧ cell.build = build ∧ cell.runId ≠ "" ∧ cell.volumeId ≠ "" ∧
  cell.exactOracles = true ∧ cell.fullReopen = true

def scored (scope : Scope) (control candidate : String) (pair : MatchedPair) : Prop :=
  matchesCell scope control pair.control ∧ matchesCell scope candidate pair.candidate ∧
    pair.candidate.withinAcceptanceLimits = true

def MatchedPair.cells (pair : MatchedPair) : List Cell :=
  [pair.control, pair.candidate]

inductive ComparisonReview where
  | noRepeatedRegression
  | unresolvedRegression
  | disposition (report : String)

def ComparisonReview.accepted : ComparisonReview → Prop
  | .noRepeatedRegression => True
  | .unresolvedRegression => False
  | .disposition report => report ≠ ""

/-- A campaign records measured limits for exactly one scope. The runtime
review binds each ID to an actual fresh execution and volume, alongside
earlier failed or refused attempts in the evidence archive. -/
def qualified (scope : Scope) (control candidate : String) (usable : Nat) (peak : DiskUse)
    (pairs : List MatchedPair) (comparison : ComparisonReview) : Prop :=
  scope.workload ≠ "" ∧ scope.environment ≠ "" ∧ scope.schedule ≠ "" ∧ scope.limits ≠ "" ∧
  control ≠ "" ∧ candidate ≠ "" ∧ fitsReferenceVolume usable peak ∧
  3 ≤ pairs.length ∧ Order.controlFirst ∈ pairs.map MatchedPair.order ∧
  Order.candidateFirst ∈ pairs.map MatchedPair.order ∧
  ((pairs.flatMap MatchedPair.cells).map Cell.runId).Nodup ∧
  ((pairs.flatMap MatchedPair.cells).map Cell.volumeId).Nodup ∧
  (∀ pair ∈ pairs, scored scope control candidate pair) ∧ comparison.accepted

theorem qualification_requires_fresh_matched_pairs
    (scope : Scope) (control candidate : String) (usable : Nat) (peak : DiskUse)
    (pairs : List MatchedPair) (comparison : ComparisonReview)
    (passed : qualified scope control candidate usable peak pairs comparison) :
    3 ≤ pairs.length ∧ Order.controlFirst ∈ pairs.map MatchedPair.order ∧
    Order.candidateFirst ∈ pairs.map MatchedPair.order ∧
    ((pairs.flatMap MatchedPair.cells).map Cell.runId).Nodup ∧
    ((pairs.flatMap MatchedPair.cells).map Cell.volumeId).Nodup := by
  obtain ⟨_, _, _, _, _, _, _, count, forward, reverse, runs, volumes, _⟩ := passed
  exact ⟨count, forward, reverse, runs, volumes⟩

theorem qualification_requires_exact_scope_and_reopen
    (scope : Scope) (control candidate : String) (usable : Nat) (peak : DiskUse)
    (pairs : List MatchedPair) (comparison : ComparisonReview)
    (passed : qualified scope control candidate usable peak pairs comparison)
    (pair : MatchedPair) (included : pair ∈ pairs) :
    matchesCell scope control pair.control ∧ matchesCell scope candidate pair.candidate ∧
      pair.candidate.withinAcceptanceLimits = true := by
  obtain ⟨_, _, _, _, _, _, _, _, _, _, _, _, allScored, _⟩ := passed
  exact allScored pair included

theorem distinct_scopes_cannot_share_a_qualifying_cell (tested claimed : Scope)
    (control candidate : String) (usable : Nat) (peak : DiskUse) (pairs : List MatchedPair)
    (comparison : ComparisonReview) (passed : qualified claimed control candidate usable peak pairs comparison)
    (pair : MatchedPair) (included : pair ∈ pairs) (observed : pair.candidate.scope = tested)
    (different : tested ≠ claimed) : False :=
  different (observed.symm.trans
    (qualification_requires_exact_scope_and_reopen claimed control candidate usable peak pairs
      comparison passed pair included).2.1.1)

theorem unresolved_regression_cannot_expand_envelope (scope : Scope) (control candidate : String)
    (usable : Nat) (peak : DiskUse) (pairs : List MatchedPair) :
    ¬ qualified scope control candidate usable peak pairs .unresolvedRegression := by
  simp [qualified, ComparisonReview.accepted]

/-- Keeping one capacity dimension unchanged cannot transfer a claim between
load profiles or from separate Graph, Search and Receipt runs to a joint run. -/
theorem equal_vertex_count_does_not_bind_offered_load (first second : Scope)
    (different : first.offeredPerSecond ≠ second.offeredPerSecond) : first ≠ second :=
  fun same => different (congrArg Scope.offeredPerSecond same)

theorem graph_only_cannot_bind_joint_scope (first second : Scope)
    (different : first.receiptRows ≠ second.receiptRows ∨ first.searchRows ≠ second.searchRows) :
    first ≠ second := by
  intro same
  rcases different with receipts | search
  · exact receipts (congrArg Scope.receiptRows same)
  · exact search (congrArg Scope.searchRows same)

private def reference32k : Scope :=
  { workload := "GraphOnly with disk Search"
    environment := "Docker Desktop Linux arm64 ext4, eight CPUs, 8 GiB, zero swap"
    schedule := "Historical #2274 GraphOnly workload"
    limits := "Historical #2274 scope, not a fresh qualification"
    vertices := 32768, edges := 98304, sources := 0
    maxDegree := 0, maxSourceBucket := 0, causalRows := 0
    receiptRows := 0, relayRows := 0, searchRows := 0, offeredPerSecond := 80 }

/-- The claim fails even if every dimension besides offered load is held equal.
The zero placeholders in the witness supply no empirical row-count evidence. -/
theorem historical_32k_profile_cannot_bind_200_rpc :
    reference32k.vertices = 32768 ∧
    reference32k ≠ { reference32k with offeredPerSecond := 200 } := by
  exact ⟨rfl, equal_vertex_count_does_not_bind_offered_load _ _ (by decide)⟩

private def examplePair (order : Order) (suffix : String) : MatchedPair :=
  { order
    control := ⟨reference32k, "baseline", "control-" ++ suffix, "before-" ++ suffix, true, true, true⟩
    candidate := ⟨reference32k, "candidate", "trial-" ++ suffix, "after-" ++ suffix, true, true, true⟩ }

/-- A consistency witness uses synthetic evidence. It makes no claim about an
actual benchmark or the historical #2274 evidence archive. -/
theorem qualification_criteria_admit_fresh_measured_campaign :
    qualified reference32k "baseline" "candidate" 100 ⟨30, 20, 5, 10, 10⟩
      [examplePair .controlFirst "1", examplePair .candidateFirst "2",
        examplePair .controlFirst "3"] .noRepeatedRegression := by
  simp [qualified, reference32k, fitsReferenceVolume, DiskUse.total, examplePair,
    MatchedPair.cells, scored, matchesCell, ComparisonReview.accepted]

/-- Measurements retain their original source and scope. Evidence review may
bind an unaffected measured route to a newer candidate for exactly that scope. -/
structure ReuseReview where
  measuredBuild : String
  assessedBuild : String
  measuredScope : Scope
  assessedScope : Scope
  report : String
  affectedPathsReviewed : Bool
  routesUnaffected : Bool

def mayReuse (review : ReuseReview) (control : String) (usable : Nat) (peak : DiskUse)
    (pairs : List MatchedPair) (comparison : ComparisonReview) : Prop :=
  qualified review.measuredScope control review.measuredBuild usable peak pairs comparison ∧
  review.assessedBuild ≠ "" ∧ review.assessedScope = review.measuredScope ∧ review.report ≠ "" ∧
  review.affectedPathsReviewed = true ∧ review.routesUnaffected = true

theorem reuse_review_cannot_extend_measured_scope (review : ReuseReview)
    (control : String) (usable : Nat) (peak : DiskUse) (pairs : List MatchedPair)
    (comparison : ComparisonReview) (different : review.assessedScope ≠ review.measuredScope) :
    ¬ mayReuse review control usable peak pairs comparison :=
  fun accepted => different accepted.2.2.1

inductive Lifecycle where
  | startup
  | writeBurst
  | walRepair
  | ttlGC
  | generationSelection
  | fullReopen
  deriving DecidableEq

inductive Account where
  | vertexDescriptor
  | edgeDescriptor
  | dictionary
  | topologyIndex
  | deadlineProjection
  | retainedHeap
  | engineCache
  | cgroup
  | cgroupAnon
  | cgroupFile
  | cgroupSlab
  | rss
  | peakScratch
  | foregroundP99
  | readinessDuration
  deriving DecidableEq

def Account.requiredFor (phase : Lifecycle) : Account → Prop
  | .foregroundP99 => phase ≠ .startup ∧ phase ≠ .fullReopen
  | .readinessDuration => phase = .startup ∨ phase = .fullReopen
  | _ => True

structure MetadataControls where
  environment : String
  durableBackend : String
  degreeRule : String
  sourceSkew : String
  memoryBudget : Nat
  admittedInFlight : Nat
  offeredPerSecond : Nat

/-- Compare recorded observations at each size under predeclared fixed
degree, skew and in-flight work. Zero is a reported value, not missing data. -/
def metadataCoverage (observed : Nat → Lifecycle → Account → Option Nat) : Prop :=
  ∀ size ∈ ([4096, 32768] : List Nat), ∀ phase account,
    account.requiredFor phase → (observed size phase account).isSome

def metadataQualified (smaller larger : MetadataControls)
    (observed : Nat → Lifecycle → Account → Option Nat) : Prop :=
  smaller = larger ∧ metadataCoverage observed

theorem missing_lifecycle_measurement_prevents_metadata_qualification
    (observed : Nat → Lifecycle → Account → Option Nat)
    (size : Nat) (tested : size ∈ ([4096, 32768] : List Nat)) (phase : Lifecycle) (account : Account)
    (required : account.requiredFor phase)
    (missing : observed size phase account = none) : ¬ metadataCoverage observed := by
  intro complete
  simpa [missing] using complete size tested phase account required

theorem changed_in_flight_limit_invalidates_metadata_comparison (smaller larger : MetadataControls)
    (observed : Nat → Lifecycle → Account → Option Nat)
    (changed : smaller.admittedInFlight ≠ larger.admittedInFlight) :
    ¬ metadataQualified smaller larger observed :=
  fun passed => changed (congrArg MetadataControls.admittedInFlight passed.1)

structure MemoryAllocation where
  engineCache : Nat
  lanternCache : Nat
  otherRuntime : Nat
  admittedWorkspace : Nat

def MemoryAllocation.total (allocation : MemoryAllocation) : Nat :=
  allocation.engineCache + allocation.lanternCache + allocation.otherRuntime +
    allocation.admittedWorkspace

/-- The control uses Tarp's cache alone. Both arms hold non-cache allocations
fixed. Measured heap and RSS remain observations, not budget settings. -/
def equalBudgetCacheComparison (control candidate : MemoryAllocation) : Prop :=
  control.lanternCache = 0 ∧ 0 < candidate.lanternCache ∧
  control.otherRuntime = candidate.otherRuntime ∧
  control.admittedWorkspace = candidate.admittedWorkspace ∧ control.total = candidate.total

theorem added_lantern_cache_at_unchanged_tarp_budget_is_not_equal_total
    (control candidate : MemoryAllocation)
    (sameTarp : control.engineCache = candidate.engineCache) :
    ¬ equalBudgetCacheComparison control candidate := by
  intro equal
  obtain ⟨old, added, runtime, workspace, total⟩ := equal
  unfold MemoryAllocation.total at total
  omega

inductive OverlapRoute where
  | mutation (publication : Storage.ApplicationCutCheck) (commit : Storage.WriteState)
  | nativeSelection (admission : Contract.Admission) (check : Storage.ReopenCheck)
      (physicalRevision : Option Nat)

def OverlapRoute.authorized : OverlapRoute → Prop
  | .mutation publication commit => Storage.releaseFromCommit publication commit
  | .nativeSelection admission check physicalRevision =>
    Contract.maySelect admission ∧ Storage.canServeReopened check physicalRevision

/-- A new overlap must be observed at the actual Lantern mutation and transfer
entry points. Each field describes an independent regression oracle. -/
structure OverlapEvidence where
  workload : String
  affectedShape : String
  needMeasured : Bool
  independentOwnership : Bool
  exactGraphAndReceipt : Bool
  exactSearchEpoch : Bool
  heldBackup : Bool
  sameResponderRelay : Bool
  safeRefusalAndReopen : Bool
  aggregateBudget : Bool
  route : OverlapRoute

def mayEnableOverlap (e : OverlapEvidence) : Prop :=
  e.workload ≠ "" ∧ e.affectedShape ≠ "" ∧ e.needMeasured = true ∧
  e.independentOwnership = true ∧ e.exactGraphAndReceipt = true ∧
  e.exactSearchEpoch = true ∧ e.heldBackup = true ∧ e.sameResponderRelay = true ∧
  e.safeRefusalAndReopen = true ∧ e.aggregateBudget = true ∧ e.route.authorized

theorem unresolved_overlap_cannot_publish_independently (e : OverlapEvidence)
    (conflict : e.independentOwnership = false) : ¬ mayEnableOverlap e := by
  intro enabled
  have owned := enabled.2.2.2.1
  simp [conflict] at owned

theorem engine_reopen_without_application_cut_cannot_enable_overlap (e : OverlapEvidence)
    (admission : Contract.Admission) (check : Storage.ReopenCheck) (physicalRevision : Option Nat)
    (route : e.route = .nativeSelection admission check physicalRevision)
    (missing : check.selectedCutVerified = false) : ¬ mayEnableOverlap e := by
  intro enabled
  obtain ⟨_, _, _, _, _, _, _, _, _, _, authority⟩ := enabled
  simp [route, OverlapRoute.authorized, Storage.canServeReopened, missing] at authority

theorem public_export_cannot_enable_native_overlap (e : OverlapEvidence)
    (admission : Contract.Admission) (check : Storage.ReopenCheck) (physicalRevision : Option Nat)
    (route : e.route = .nativeSelection admission check physicalRevision)
    (isPublic : admission.authority = .publicClient) : ¬ mayEnableOverlap e := by
  intro enabled
  obtain ⟨_, _, _, _, _, _, _, _, _, _, authority⟩ := enabled
  rw [route, OverlapRoute.authorized] at authority
  exact Contract.public_export_cannot_select admission isPublic authority.1

structure ExpansionDemand where
  workload : String
  measuredEnvelope : String
  beyondMeasuredPartition : Bool
  independentlyRoutable : Bool

def mayDesignRouting (demand : ExpansionDemand) : Prop :=
  demand.workload ≠ "" ∧ demand.measuredEnvelope ≠ "" ∧
  demand.beyondMeasuredPartition = true ∧ demand.independentlyRoutable = true

theorem sizing_example_does_not_authorize_routing (demand : ExpansionDemand)
    (unnamed : demand.workload = "") : ¬ mayDesignRouting demand := by
  simp [mayDesignRouting, unnamed]

structure MediaEvidence where
  workload : String
  environment : String
  declaredLimits : String
  physicalHost : Bool
  verifiedColdState : Bool
  physicalReadEvidence : Bool
  metLimits : Bool

def mediaQualified (media : MediaEvidence) : Prop :=
  media.workload ≠ "" ∧ media.environment ≠ "" ∧ media.declaredLimits ≠ "" ∧
  media.physicalHost = true ∧ media.verifiedColdState = true ∧
  media.physicalReadEvidence = true ∧ media.metLimits = true

theorem virtual_cold_read_cannot_qualify_physical_media (media : MediaEvidence)
    (virtual : media.physicalHost = false) : ¬ mediaQualified media := by
  simp [mediaQualified, virtual]

inductive Need where
  | unevaluated
  | noDemand
  | demandExists
  | supportedRegression
  deriving DecidableEq

/-- A future expansion may receive an explicit disposition after review.
The retained envelope and the trigger for reconsideration stay recorded. -/
structure Disposition where
  need : Need
  review : String
  retainedEnvelope : String
  revisitTrigger : String

def mayDefer (decision : Disposition) : Prop :=
  decision.need = .noDemand ∧ decision.review ≠ "" ∧
  decision.retainedEnvelope ≠ "" ∧ decision.revisitTrigger ≠ ""

theorem unevaluated_need_cannot_defer_goal (decision : Disposition)
    (unknown : decision.need = .unevaluated) : ¬ mayDefer decision := by
  simp [mayDefer, unknown]

theorem supported_regression_cannot_be_deferred_as_expansion (decision : Disposition)
    (defect : decision.need = .supportedRegression) : ¬ mayDefer decision := by
  simp [mayDefer, defect]

end Lantern.CapacityFollowup
