import Std

namespace Lantern.Storage

abbrev Bytes := List UInt8

inductive Write where
  | put (key value : Bytes)
  | delete (key : Bytes)

/-- This is the complete application-to-engine vocabulary of the model.
The caller encodes its rows before issuing an operation. -/
inductive Operation where
  | point (pin : Nat) (key : Bytes)
  | ordered (pin : Nat) (lower upper : Bytes)
  | pin
  | release (pin : Nat)
  | batch (writes : List Write)
  | checkpoint
  | nativeImage (pin : Nat)
  | openNativeImage (image : Bytes)
  | compact

inductive WriteState where
  | notApplied
  | committed (revision : Nat)
  | indeterminate
  deriving DecidableEq

inductive Observation where
  | records (rows : List (Bytes × Bytes))
  | pinned (id revision : Nat)
  | write (state : WriteState)
  | physicalImage (image : Bytes)
  | opened (revision : Nat)
  | storageRefusal

def observe {S : Type} (engine : S → Operation → S × Observation) (initial : S) :
    List Operation → List Observation
  | [] => []
  | op :: rest =>
    let (next, seen) := engine initial op
    seen :: observe engine next rest

theorem same_opaque_operations_produce_same_storage_observations {S App : Type}
    (engine : S → Operation → S × Observation) (initial : S)
    (compile : App → List Operation) (left right : App)
    (same : compile left = compile right) :
    observe engine initial (compile left) = observe engine initial (compile right) :=
  congrArg (observe engine initial) same

inductive Maintenance where
  | checkpoint
  | compact

def Maintenance.operation : Maintenance → Operation
  | .checkpoint => .checkpoint
  | .compact => .compact

/-- Only generic physical maintenance operations are issued. Application
deletes are independent writes through `Operation.batch`. -/
def runMaintenance {S : Type} (engine : S → Operation → S × Observation) (initial : S) :
    List Maintenance → S
  | [] => initial
  | op :: rest => runMaintenance engine (engine initial op.operation).1 rest

/-- `visibleRows` includes the current view and each existing pinned view.
The storage contract requires preserving those abstract observations for each
maintenance step. Physical layout and cache changes are outside that view. -/
theorem maintenance_preserves_application_input {S : Type}
    (engine : S → Operation → S × Observation)
    (visibleRows : S → Option Nat → List (Bytes × Bytes))
    (preserves : ∀ state op view, visibleRows (engine state (Maintenance.operation op)).1 view =
      visibleRows state view)
    (initial : S) (steps : List Maintenance) (view : Option Nat) :
    visibleRows (runMaintenance engine initial steps) view = visibleRows initial view := by
  induction steps generalizing initial with
  | nil => rfl
  | cons op rest ih =>
    rw [runMaintenance, ih, preserves]

structure ApplicationCutCheck where
  revision : Nat
  exactInterpretation : Bool
  authorizedRelease : Bool

def releaseFromCommit (check : ApplicationCutCheck) (physical : WriteState) : Prop :=
  physical = .committed check.revision ∧ check.exactInterpretation = true ∧ check.authorizedRelease = true

theorem physical_commit_cannot_grant_application_authority (check : ApplicationCutCheck)
    (forbidden : check.authorizedRelease = false) :
    ¬ releaseFromCommit check (.committed check.revision) := by
  simp [releaseFromCommit, forbidden]

/-- The result of an already-issued engine operation is input to Lantern's
publication decision. Only a committed write can release a revision. -/
def releaseRevision (check : ApplicationCutCheck) (seen : Observation) : Option Nat :=
  match seen with
  | .write state =>
    letI : Decidable (releaseFromCommit check state) := by
      unfold releaseFromCommit
      infer_instance
    if releaseFromCommit check state then some check.revision else none
  | _ => none

theorem selected_write_requires_exact_lantern_evidence (check : ApplicationCutCheck)
    (state : WriteState) (revision : Nat) :
    releaseRevision check (.write state) = some revision ↔
      releaseFromCommit check state ∧ check.revision = revision := by
  by_cases allowed : releaseFromCommit check state <;> simp [releaseRevision, allowed]

/-- The application chooses which opaque operation to issue. For a fixed
operation, it independently decides whether to publish the observed result. -/
def stepWithPublication {S : Type} (engine : S → Operation → S × Observation)
    (initial : S) (op : Operation) (check : ApplicationCutCheck) :
    (S × Observation) × Option Nat :=
  let physical := engine initial op
  (physical, releaseRevision check physical.2)

theorem lantern_policy_preserves_physical_step {S : Type}
    (engine : S → Operation → S × Observation) (initial : S) (op : Operation)
    (first second : ApplicationCutCheck) :
    (stepWithPublication engine initial op first).1 =
      (stepWithPublication engine initial op second).1 := rfl

theorem same_committed_cut_can_release_differently {S : Type}
    (engine : S → Operation → S × Observation) (initial : S) (op : Operation) (revision : Nat)
    (selected : (engine initial op).2 = .write (.committed revision)) :
    (stepWithPublication engine initial op ⟨revision, true, true⟩).2 = some revision ∧
    (stepWithPublication engine initial op ⟨revision, true, false⟩).2 = none ∧
    (stepWithPublication engine initial op ⟨revision, false, true⟩).2 = none := by
  simp [stepWithPublication, selected, releaseRevision, releaseFromCommit]

structure ReopenCheck where
  revision : Nat
  selectedCutVerified : Bool
  replayVerified : Bool
  authorityVerified : Bool

def canServeReopened (check : ReopenCheck) (physical : Option Nat) : Prop :=
  physical = some check.revision ∧ check.selectedCutVerified = true ∧
    check.replayVerified = true ∧ check.authorityVerified = true

theorem physical_image_cannot_certify_application_reopen (check : ReopenCheck)
    (unverified : check.selectedCutVerified = false) :
    ¬ canServeReopened check (some check.revision) := by
  simp [canServeReopened, unverified]

/-- The adapter supplies the independently verified user sequence of the
physical image and the user sequence bound by its application witness. -/
def selectBackupImage (pinned : Nat) (image witness : Option Nat) : Option Nat :=
  if image = some pinned ∧ witness = some pinned then some pinned else none

theorem backup_selection_requires_matching_pinned_cut (pinned selected : Nat)
    (image witness : Option Nat) :
    selectBackupImage pinned image witness = some selected ↔
      image = some pinned ∧ witness = some pinned ∧ pinned = selected := by
  by_cases matching : image = some pinned ∧ witness = some pinned <;>
    simp [selectBackupImage, matching, and_left_comm, and_comm]

end Lantern.Storage
