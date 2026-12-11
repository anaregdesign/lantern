import Std

namespace Lantern.Storage

abbrev Bytes := List UInt8

inductive Write where
  | put (key value : Bytes)
  | delete (key : Bytes)

def Write.key : Write → Bytes
  | .put key _ | .delete key => key

def Write.value : Write → Option Bytes
  | .put _ value => some value
  | .delete _ => none

abbrev View := Bytes → Option Bytes

/-- Coalescing has already selected the final edit for each key. -/
def readEdited (before : View) (key : Bytes) : List Write → Option Bytes
  | [] => before key
  | write :: rest => if key = write.key then write.value else readEdited before key rest

private theorem readEdited_of_absent_key (before : View) (key : Bytes) (writes : List Write)
    (absent : key ∉ writes.map Write.key) : readEdited before key writes = before key := by
  induction writes with
  | nil => rfl
  | cons write rest ih =>
    have parts : key ≠ write.key ∧ key ∉ rest.map Write.key := by
      simpa using absent
    simp [readEdited, parts.1, ih parts.2]

def effectiveWrite (pinned : View) : Write → Bool
  | .put _ _ => true
  | .delete key => (pinned key).isSome

/-- Seal the final edits under a pinned application cut. The engine receives
only the resulting puts and deletes and does not query the cut for the planner. -/
def sealWrites (pinned : View) : List Write → List Write
  | [] => []
  | write :: rest =>
    if effectiveWrite pinned write then write :: sealWrites pinned rest else sealWrites pinned rest

theorem sealed_writes_preserve_exact_pinned_effect (pinned : View) (key : Bytes)
    (writes : List Write) (unique : (writes.map Write.key).Nodup) :
    readEdited pinned key (sealWrites pinned writes) = readEdited pinned key writes := by
  induction writes with
  | nil => rfl
  | cons write rest ih =>
    have tail := (List.nodup_cons.mp unique).2
    have head := (List.nodup_cons.mp unique).1
    cases write with
    | put row value =>
      simp [sealWrites, effectiveWrite, readEdited, ih tail]
    | delete row =>
      cases before : pinned row with
      | some value =>
        simp [sealWrites, effectiveWrite, readEdited, before, ih tail]
      | none =>
        by_cases sameKey : key = row
        · subst key
          have absent : row ∉ rest.map Write.key := head
          simpa [sealWrites, effectiveWrite, readEdited, before, ih tail, Write.key, Write.value]
            using readEdited_of_absent_key pinned row rest absent
        · simp [sealWrites, effectiveWrite, readEdited, before, sameKey, ih tail,
            Write.key]

theorem sealed_writes_restaging_matches_same_cut (left right : View) (writes : List Write)
    (same : ∀ key, (left key).isSome = (right key).isSome) :
    sealWrites left writes = sealWrites right writes := by
  have decisions : effectiveWrite left = effectiveWrite right := by
    funext write
    cases write with
    | put key value => rfl
    | delete key => exact same key
  induction writes with
  | nil => rfl
  | cons write rest ih => simp [sealWrites, decisions, ih]

/-- A count-limited input needs at most one additional edit to identify the
first excessive entry. A byte limit may stop the plan earlier. -/
def stagedCountPrefix (limit : Nat) (sealed : List Write) : List Write :=
  sealed.take (limit + 1)

theorem staged_count_prefix_is_bounded (limit : Nat) (sealed : List Write) :
    (stagedCountPrefix limit sealed).length ≤ limit + 1 := by
  rw [stagedCountPrefix, List.length_take]
  exact Nat.min_le_left _ _

theorem staged_count_prefix_keeps_every_admissible_edit (limit : Nat) (sealed : List Write)
    (fits : sealed.length ≤ limit) : stagedCountPrefix limit sealed = sealed := by
  exact List.take_of_length_le (by omega)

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

theorem uncommitted_write_cannot_release_revision (check : ApplicationCutCheck) :
    releaseRevision check (.write .notApplied) = none ∧
    releaseRevision check (.write .indeterminate) = none := by
  simp [releaseRevision, releaseFromCommit]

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

/-- The verified identity binds the physical store, generation and exact
attachment. Any narrower version or digest must prove that identity. -/
structure DecodedRow (Identity Value : Type) where
  identity : Identity
  value : Value

def reuseDecodedRow {Identity Value Failure : Type} [DecidableEq Identity]
    (decode : Identity → Except Failure Value) (identity : Identity) :
    Option (DecodedRow Identity Value) → Except Failure Value
  | none => decode identity
  | some cached => if cached.identity = identity then .ok cached.value else decode identity

theorem verified_decode_matches_hit_or_eviction {Identity Value Failure : Type}
    [DecidableEq Identity] (decode : Identity → Except Failure Value) (identity : Identity)
    (cached : Option (DecodedRow Identity Value))
    (verified : ∀ entry, cached = some entry → decode entry.identity = .ok entry.value) :
    reuseDecodedRow decode identity cached = decode identity := by
  cases cached with
  | none => rfl
  | some entry =>
    by_cases same : entry.identity = identity
    · subst identity
      simp [reuseDecodedRow, verified entry rfl]
    · simp [reuseDecodedRow, same]

def releaseDecodedRow {Identity Value Failure : Type} [DecidableEq Identity]
    (admission : Except Failure Unit) (live : Bool)
    (decode : Identity → Except Failure Value) (identity : Identity)
    (cached : Option (DecodedRow Identity Value)) : Except Failure (Option Value) :=
  admission.bind fun _ => (reuseDecodedRow decode identity cached).map fun value =>
    if live then some value else none

theorem decoded_cache_preserves_refusal_and_liveness {Identity Value Failure : Type}
    [DecidableEq Identity] (admission : Except Failure Unit) (live : Bool)
    (decode : Identity → Except Failure Value) (identity : Identity)
    (cached : Option (DecodedRow Identity Value))
    (verified : ∀ entry, cached = some entry → decode entry.identity = .ok entry.value) :
    releaseDecodedRow admission live decode identity cached =
      releaseDecodedRow admission live decode identity none := by
  unfold releaseDecodedRow
  rw [verified_decode_matches_hit_or_eviction decode identity cached verified]
  rfl

end Lantern.Storage
