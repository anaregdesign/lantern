import Std

namespace Lantern.Implementation

inductive Requirement where
  | deploymentAuthority | dependencyOwnership | storageEngineOwnership | transferFormats | removedProductionPaths
  | graphValues | vertexMutation | edgeSources | edgeDisclosure | batchMutation
  | readAuthorization | pointScanCount | degreeTraversal | search
  | logicalExport | watchStatus | admission | evictionTransparency
  | publication | receiptContinuity | orderedRelay | signedSnapshot | countedResume
  | certifiedReopen | retirement | physicalBackup | fixedBudgetQualification | cacheComparison
  | haTopology | haMembership | haRouting | haSynchronization | haRecovery | haD4Coverage | haQualification
  | securityProfiles | credentials | roles | currentAuthority | management | securityQualification
  | serviceWire | serviceAdmission | serviceReadiness | clientContinuity | servicePerformance
  | serviceRecovery | serviceQualification
  deriving BEq, DecidableEq, Repr

def requirements : List Requirement :=
  [.deploymentAuthority, .dependencyOwnership, .storageEngineOwnership, .transferFormats, .removedProductionPaths,
   .graphValues, .vertexMutation, .edgeSources, .edgeDisclosure, .batchMutation,
   .readAuthorization, .pointScanCount, .degreeTraversal, .search, .logicalExport,
   .watchStatus, .admission, .evictionTransparency, .publication, .receiptContinuity,
   .orderedRelay, .signedSnapshot, .countedResume, .certifiedReopen, .retirement,
   .physicalBackup, .fixedBudgetQualification, .cacheComparison,
   .haTopology, .haMembership, .haRouting, .haSynchronization, .haRecovery, .haD4Coverage, .haQualification,
   .securityProfiles, .credentials, .roles, .currentAuthority, .management, .securityQualification,
   .serviceWire, .serviceAdmission, .serviceReadiness, .clientContinuity, .servicePerformance,
   .serviceRecovery, .serviceQualification]

theorem requirements_are_exhaustive (requirement : Requirement) :
    requirements.contains requirement = true := by
  cases requirement <;> decide

/-- Headings are checked against the normative Markdown by VerifySpecification. -/
def Requirement.section : Requirement → String × String
  | .deploymentAuthority => ("docs/specification.md", "Profile and authority")
  | .dependencyOwnership => ("docs/specification.md", "Logical behavior and lifetime")
  | .storageEngineOwnership => ("docs/specification.md", "Storage engine and application authority")
  | .transferFormats | .removedProductionPaths =>
    ("docs/specification.md", "Transfer boundaries and version cutover")
  | .fixedBudgetQualification | .cacheComparison =>
    ("docs/specification.md", "Evidence required for implementation completion")
  | .graphValues => ("docs/specification/graph.md", "Logical data")
  | .vertexMutation => ("docs/specification/graph.md", "Vertex mutations")
  | .edgeSources => ("docs/specification/graph.md", "Edge Sources and mutations")
  | .edgeDisclosure => ("docs/specification/graph.md", "Endpoint policy and disclosure")
  | .batchMutation => ("docs/specification/graph.md", "Batches and prefix deletes")
  | .readAuthorization => ("docs/specification/queries.md", "Data access")
  | .pointScanCount => ("docs/specification/queries.md", "Point, scan and count")
  | .degreeTraversal => ("docs/specification/queries.md", "Degree and traversal")
  | .search => ("docs/specification/queries.md", "Search")
  | .logicalExport | .watchStatus =>
    ("docs/specification/queries.md", "Exports, change stream and status")
  | .admission | .evictionTransparency =>
    ("docs/specification/durability.md", "Committed state and admission")
  | .publication => ("docs/specification/durability.md", "Mutation publication and interruption")
  | .receiptContinuity => ("docs/specification/durability.md", "Receipts and continuity")
  | .orderedRelay | .signedSnapshot | .countedResume =>
    ("docs/specification/durability.md", "Replication and Snapshot")
  | .certifiedReopen | .retirement | .physicalBackup =>
    ("docs/specification/durability.md", "Opening, maintenance and Backup")
  | .haTopology => ("docs/specification/ha.md", "Topology and acknowledged durability")
  | .haMembership => ("docs/specification/ha.md", "Workload membership and authority")
  | .haRouting => ("docs/specification/ha.md", "Routing and partition behavior")
  | .haSynchronization => ("docs/specification/ha.md", "Peer synchronization and resource ownership")
  | .haRecovery => ("docs/specification/ha.md", "Node recovery and destructive loss")
  | .haD4Coverage => ("docs/specification/ha.md", "Cross-publisher D4 coverage")
  | .haQualification => ("docs/specification/ha.md", "Implementation and qualification")
  | .securityProfiles => ("docs/specification/security.md", "Profiles and private trust")
  | .credentials => ("docs/specification/security.md", "Credential verification and sessions")
  | .roles => ("docs/specification/security.md", "Roles and resource scope")
  | .currentAuthority => ("docs/specification/security.md", "Current authority and output")
  | .management => ("docs/specification/security.md", "Management and issuance")
  | .securityQualification => ("docs/specification/security.md", "Security evidence")
  | .serviceWire => ("docs/specification/service.md", "Public wire and capabilities")
  | .serviceAdmission => ("docs/specification/service.md", "Admission, framing and cancellation")
  | .serviceReadiness => ("docs/specification/service.md", "Readiness and drain")
  | .clientContinuity => ("docs/specification/service.md", "Client retry and resume")
  | .servicePerformance => ("docs/specification/service.md", "Performance and measurement")
  | .serviceRecovery => ("docs/specification/service.md", "Recovery objectives and measurement")
  | .serviceQualification => ("docs/specification/service.md", "Qualification and open evidence")

inductive EvidenceKind where
  | sourceAudit | realWire | interruptionRestart | physicalCapacity | fixedBudgetScale
  | equalBudgetComparison
  | signedPartitionRecovery | configuredAuthority | measuredServiceEnvelope
  deriving BEq, DecidableEq, Repr

/-- Evidence kinds are independent. A configured-quota or fault-injection result
    belongs to its actual kind. Kernel ENOSPC and a new process must be observed
    for a physical-capacity claim. Lean source proofs do not issue these records. -/
def Requirement.evidence : Requirement → List EvidenceKind
  | .dependencyOwnership | .storageEngineOwnership | .removedProductionPaths | .deploymentAuthority | .transferFormats
  | .graphValues | .edgeDisclosure | .readAuthorization | .pointScanCount | .degreeTraversal
  | .logicalExport | .watchStatus => [.sourceAudit, .realWire]
  | .vertexMutation | .edgeSources | .batchMutation | .search | .publication
  | .receiptContinuity | .orderedRelay | .signedSnapshot =>
    [.sourceAudit, .realWire, .interruptionRestart]
  | .countedResume | .admission | .evictionTransparency =>
    [.sourceAudit, .realWire, .fixedBudgetScale]
  | .certifiedReopen | .retirement | .physicalBackup =>
    [.sourceAudit, .realWire, .interruptionRestart, .physicalCapacity]
  | .fixedBudgetQualification => [.realWire, .interruptionRestart, .physicalCapacity, .fixedBudgetScale]
  | .cacheComparison => [.equalBudgetComparison]
  | .haTopology | .securityProfiles | .credentials | .roles | .serviceWire =>
    [.sourceAudit, .realWire]
  | .haMembership | .haRouting | .haSynchronization =>
    [.sourceAudit, .realWire, .signedPartitionRecovery]
  | .haRecovery => [.sourceAudit, .realWire, .signedPartitionRecovery, .interruptionRestart, .physicalCapacity]
  | .haD4Coverage => [.sourceAudit, .realWire, .signedPartitionRecovery, .interruptionRestart]
  | .haQualification => [.signedPartitionRecovery, .interruptionRestart, .configuredAuthority]
  | .currentAuthority | .management | .securityQualification =>
    [.sourceAudit, .realWire, .configuredAuthority]
  | .serviceAdmission => [.sourceAudit, .realWire, .fixedBudgetScale]
  | .serviceReadiness | .clientContinuity => [.sourceAudit, .realWire, .interruptionRestart]
  | .servicePerformance | .serviceQualification => [.fixedBudgetScale, .measuredServiceEnvelope]
  | .serviceRecovery => [.realWire, .signedPartitionRecovery, .interruptionRestart, .measuredServiceEnvelope]

inductive Work where
  | profilesAndWire | graphPlans | publicationAndReceipts | publicReads
  | peerContinuity | storageLifecycle | resourceAdmission | productionCutover
  | cacheComparison
  deriving BEq, DecidableEq, Repr

def Work.issue : Work → Nat
  | .profilesAndWire | .graphPlans | .publicationAndReceipts | .productionCutover => 2416
  | .publicReads | .peerContinuity | .storageLifecycle | .resourceAdmission | .cacheComparison => 2415

structure Package where
  work : Work
  contracts : List Requirement
  dependsOn : List Work

/-- Dependencies organize closure on one assembled candidate. They do not
    prescribe implementation order, intermediate releases, or interim tests. -/
def plan : List Package :=
  [⟨.profilesAndWire, [.deploymentAuthority, .transferFormats, .graphValues, .haTopology,
     .securityProfiles, .credentials, .serviceWire], []⟩,
   ⟨.graphPlans, [.vertexMutation, .edgeSources, .edgeDisclosure, .batchMutation], [.profilesAndWire]⟩,
   ⟨.publicationAndReceipts, [.publication, .receiptContinuity, .management, .clientContinuity], [.graphPlans]⟩,
   ⟨.publicReads, [.readAuthorization, .pointScanCount, .degreeTraversal, .search, .logicalExport,
     .watchStatus, .roles, .currentAuthority], [.publicationAndReceipts]⟩,
   ⟨.peerContinuity, [.orderedRelay, .countedResume, .haMembership, .haRouting,
     .haSynchronization, .haD4Coverage, .serviceReadiness], [.publicationAndReceipts]⟩,
   ⟨.storageLifecycle, [.signedSnapshot, .certifiedReopen, .retirement, .physicalBackup, .haRecovery, .serviceRecovery],
     [.publicReads, .peerContinuity]⟩,
   ⟨.resourceAdmission, [.admission, .evictionTransparency, .fixedBudgetQualification,
     .serviceAdmission, .servicePerformance],
     [.storageLifecycle]⟩,
   ⟨.productionCutover, [.dependencyOwnership, .storageEngineOwnership, .removedProductionPaths, .haQualification,
     .securityQualification, .serviceQualification], [.resourceAdmission]⟩,
   ⟨.cacheComparison, [.cacheComparison], [.productionCutover]⟩]

def prerequisiteOrder (seen : List Work) : List Package → Bool
  | [] => true
  | package :: rest =>
    !seen.contains package.work && package.dependsOn.all seen.contains &&
      prerequisiteOrder (package.work :: seen) rest

theorem package_order_has_no_duplicates_or_forward_dependencies :
    prerequisiteOrder [] plan = true := by decide

theorem each_work_package_is_defined_once (work : Work) :
    (plan.filter (fun package => package.work == work)).length = 1 := by
  cases work <;> decide

theorem each_requirement_has_one_accountable_package (requirement : Requirement) :
    ((plan.flatMap Package.contracts).filter (· == requirement)).length = 1 := by
  cases requirement <;> decide

theorem each_requirement_has_at_least_one_evidence_exit (requirement : Requirement) :
    requirement.evidence ≠ [] := by
  cases requirement <;> decide

inductive Result where
  | passed | failed | incomplete
  deriving BEq, DecidableEq, Repr

/-- An Issue can select one reviewed result per candidate/requirement/kind.
    Review establishes the claimed test scope and source provenance externally. -/
structure Artifact where
  tree : String
  requirement : Requirement
  kind : EvidenceKind
  result : Result
  reference : String

private def artifactMatches (tree : String) (requirement : Requirement) (kind : EvidenceKind)
    (artifact : Artifact) : Bool :=
  artifact.tree == tree && artifact.requirement == requirement && artifact.kind == kind

def evidenceAccepted (tree : String) (requirement : Requirement) (kind : EvidenceKind)
    (artifacts : List Artifact) : Bool :=
  match artifacts.filter (artifactMatches tree requirement kind) with
  | [artifact] => !tree.isEmpty && artifact.result == .passed && !artifact.reference.isEmpty
  | _ => false

def packageEvidence (tree : String) (artifacts : List Artifact) (package : Package) : Bool :=
  package.contracts.all (fun requirement =>
    requirement.evidence.all (fun kind => evidenceAccepted tree requirement kind artifacts))

def findPackage (work : Work) : Option Package :=
  plan.find? (fun package => package.work == work)

def ready (tree : String) (artifacts : List Artifact) : Nat → Work → Bool
  | 0, _ => false
  | depth + 1, work =>
    match findPackage work with
    | none => false
    | some package =>
      packageEvidence tree artifacts package &&
        package.dependsOn.all (fun prerequisite => ready tree artifacts depth prerequisite)

def mayClose (tree : String) (artifacts : List Artifact) (work : Work) : Bool :=
  ready tree artifacts plan.length work

theorem wrong_tree_result_cannot_qualify
    (tree : String) (requirement : Requirement) (kind : EvidenceKind)
    (artifact : Artifact) (differentTree : (artifact.tree == tree) = false) :
    evidenceAccepted tree requirement kind [artifact] = false := by
  simp [evidenceAccepted, artifactMatches, differentTree]

theorem failed_result_cannot_qualify
    (tree : String) (requirement : Requirement) (kind : EvidenceKind)
    (artifact : Artifact) (failure : artifact.result = .failed) :
    evidenceAccepted tree requirement kind [artifact] = false := by
  cases matching : artifactMatches tree requirement kind artifact
  · simp [evidenceAccepted, matching]
  · have rejected : (Result.failed == Result.passed) = false := by decide
    simp [evidenceAccepted, matching, failure, rejected]

theorem no_qualification_for_an_unidentified_source
    (requirement : Requirement) (kind : EvidenceKind) (artifacts : List Artifact) :
    evidenceAccepted "" requirement kind artifacts = false := by
  unfold evidenceAccepted
  split <;> rfl

theorem restart_evidence_cannot_qualify_physical_capacity
    (tree : String) (requirement : Requirement) (reference : String) :
    evidenceAccepted tree requirement .physicalCapacity
      [⟨tree, requirement, .interruptionRestart, .passed, reference⟩] = false := by
  have different : (EvidenceKind.interruptionRestart == EvidenceKind.physicalCapacity) = false :=
    by decide
  simp [evidenceAccepted, artifactMatches, different]

theorem prerequisite_and_local_evidence_are_required
    (tree : String) (artifacts : List Artifact) (work : Work) (package : Package)
    (depth : Nat) (found : findPackage work = some package)
    (closed : ready tree artifacts (depth + 1) work = true) :
    packageEvidence tree artifacts package = true ∧
      ∀ dependency ∈ package.dependsOn, ready tree artifacts depth dependency = true := by
  simp only [ready, found, Bool.and_eq_true] at closed
  exact ⟨closed.1, List.all_eq_true.mp closed.2⟩

theorem closing_a_package_requires_every_exact_tree_artifact
    (tree : String) (artifacts : List Artifact) (work : Work) (package : Package)
    (found : findPackage work = some package) (closed : mayClose tree artifacts work = true)
    (requirement : Requirement) (part : requirement ∈ package.contracts)
    (kind : EvidenceKind) (required : kind ∈ requirement.evidence) :
    evidenceAccepted tree requirement kind artifacts = true := by
  have checked := prerequisite_and_local_evidence_are_required tree artifacts work package
    (plan.length - 1) found closed
  exact List.all_eq_true.mp (List.all_eq_true.mp checked.1 requirement part) kind required

theorem cache_comparison_awaits_production_cutover
    (tree : String) (artifacts : List Artifact)
    (closed : mayClose tree artifacts .cacheComparison = true) :
    ready tree artifacts (plan.length - 1) .productionCutover = true := by
  have checked := prerequisite_and_local_evidence_are_required tree artifacts .cacheComparison
    ⟨.cacheComparison, [.cacheComparison], [.productionCutover]⟩ (plan.length - 1) rfl closed
  exact checked.2 .productionCutover (by simp)

theorem formal_baseline_without_production_artifacts_leaves_all_packages_open
    (tree : String) (work : Work) : mayClose tree [] work = false := by
  cases work <;> rfl

end Lantern.Implementation
