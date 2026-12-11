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

end Lantern.Storage
