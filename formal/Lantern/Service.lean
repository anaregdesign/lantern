import Lantern.Durability

namespace Lantern.Service

/-! Public request ownership, client retry and measured service evidence. -/

def publicReceiptIdentity {Identity : Type}
    (oidc ledger certified authorized : Bool) (identity : Identity) : Option Identity :=
  if oidc && ledger && certified && authorized then some identity else none

theorem off_receipt_ledger_keeps_public_capability_disabled {Identity : Type}
    (ledger certified authorized : Bool) (identity : Identity) :
    publicReceiptIdentity false ledger certified authorized identity = none := by
  simp [publicReceiptIdentity]

theorem receipt_disclosure_requires_certified_authorized_runtime {Identity : Type}
    (oidc ledger certified authorized : Bool) (identity disclosed : Identity) :
    publicReceiptIdentity oidc ledger certified authorized identity = some disclosed ↔
      oidc = true ∧ ledger = true ∧ certified = true ∧ authorized = true ∧ identity = disclosed := by
  cases oidc <;> cases ledger <;> cases certified <;> cases authorized <;>
    simp [publicReceiptIdentity]

inductive RequestPhase where
  | active | draining | released
  deriving DecidableEq

structure Charge where
  input : Nat
  workspace : Nat
  output : Nat
  deriving DecidableEq

def Charge.total (c : Charge) : Nat := c.input + c.workspace + c.output

structure RequestOwner where
  phase : RequestPhase
  charge : Charge
  borrowers : Nat
  deriving DecidableEq

def heldBytes (owner : RequestOwner) : Nat :=
  if owner.phase = .released then 0 else owner.charge.total

/-- New work also reserves the old representation while that representation is held. -/
def admitGrowth (limit otherOwners : Nat) (owner : RequestOwner) (additional : Charge) :
    Option RequestOwner :=
  let charge : Charge := ⟨owner.charge.input + additional.input,
    owner.charge.workspace + additional.workspace, owner.charge.output + additional.output⟩
  if owner.phase = .active ∧ otherOwners + charge.total ≤ limit then
    some { owner with charge }
  else none

theorem admission_preserves_limit (limit otherOwners : Nat) (owner next : RequestOwner)
    (additional : Charge) (admitted : admitGrowth limit otherOwners owner additional = some next) :
    otherOwners + heldBytes next ≤ limit := by
  dsimp [admitGrowth] at admitted
  split at admitted
  next ok =>
    cases admitted
    simpa [heldBytes, ok.1] using ok.2
  next => contradiction

def cancel (owner : RequestOwner) : RequestOwner :=
  if owner.phase = .active then { owner with phase := .draining } else owner

theorem cancel_retains_charge (owner : RequestOwner) :
    heldBytes (cancel owner) = heldBytes owner ∧ (cancel owner).borrowers = owner.borrowers := by
  unfold cancel
  split
  next active => simp [heldBytes, active]
  next => exact ⟨rfl, rfl⟩

def returnCredit (owner : RequestOwner) : Option RequestOwner :=
  if owner.phase = .draining ∧ owner.borrowers = 0 then
    some { owner with phase := .released }
  else none

theorem borrowers_block_release (owner : RequestOwner) (borrowed : owner.borrowers ≠ 0) :
    returnCredit (cancel owner) = none := by
  have same := (cancel_retains_charge owner).2
  simp [returnCredit, same, borrowed]

inductive RetryAction where
  | stop | retryBound | readStatus
  deriving DecidableEq

structure CursorBinding where
  responder : Nat
  requestShape : Durability.Bytes
  authorityScope : Durability.Bytes
  deriving DecidableEq

def retryCursor (original candidate : CursorBinding) (live : Bool) : RetryAction :=
  if live && decide (original = candidate) then .retryBound else .stop

theorem cursor_replay_requires_its_binding (original candidate : CursorBinding) (live : Bool)
    (retry : retryCursor original candidate live = .retryBound) : original = candidate := by
  unfold retryCursor at retry
  split at retry
  next allowed =>
    simp only [Bool.and_eq_true, decide_eq_true_eq] at allowed
    exact allowed.2
  next => contradiction

structure ReceiptAttempt where
  identity : Durability.ReceiptIdentity
  responder : Nat
  certifiedGeneration : Nat
  deriving DecidableEq

inductive ReceiptStatusObservation where
  | unchecked | pending | terminal
  deriving DecidableEq

/-- Called after possible dispatch. Offline admission can require a status probe
before any resend. A pending observation alone cannot prove continuity. -/
def recoverReceipt (original : ReceiptAttempt) (current : Option ReceiptAttempt)
    (status : ReceiptStatusObservation) (eligible withinBudget statusFirst : Bool) : RetryAction :=
  if !withinBudget || decide (status = .terminal) then .stop
  else if eligible && decide (current = some original) &&
      (!statusFirst || decide (status = .pending)) then .retryBound
  else .readStatus

theorem changed_receipt_continuity_is_status_only (original current : ReceiptAttempt)
    (changed : current ≠ original) (eligible statusFirst : Bool) :
    recoverReceipt original (some current) .unchecked eligible true statusFirst = .readStatus := by
  simp [recoverReceipt, changed]

theorem pending_status_cannot_replace_receipt_continuity (original : ReceiptAttempt)
    (eligible : Bool) :
    recoverReceipt original none .pending eligible true true = .readStatus := by
  simp [recoverReceipt]

inductive Outcome where
  | success (latencyNs : Nat)
  | refused | deadline | cancelled | failed | pending
  deriving BEq, DecidableEq

def successfulLatency : Outcome → Option Nat
  | .success latency => some latency
  | _ => none

def successCount (outcomes : List Outcome) : Nat := (outcomes.filterMap successfulLatency).length

def steadyP99 (outcomes : List Outcome) : Option Nat :=
  let samples := (outcomes.filterMap successfulLatency).mergeSort
  samples[(99 * samples.length + 99) / 100 - 1]?

/-- Number of correct logical completions divided by elapsed ns. Keep the
integer numerator and denominator for reporting and exact threshold checks. -/
def goodput (outcomes : List Outcome) (elapsedNs : Nat) : Nat × Nat :=
  (successCount outcomes * 1000000000, elapsedNs)

theorem refusals_do_not_increase_goodput (outcomes : List Outcome) (elapsedNs : Nat) :
    goodput (.refused :: .deadline :: outcomes) elapsedNs = goodput outcomes elapsedNs := by
  rfl

structure Window where
  elapsedNs : Nat
  offered : Nat
  outcomes : List Outcome

def validWindow (minimumSamples : Nat) (w : Window) : Prop :=
  w.elapsedNs > 0 ∧ w.offered = w.outcomes.length ∧ .pending ∉ w.outcomes ∧
    minimumSamples > 0 ∧ minimumSamples ≤ successCount w.outcomes

theorem incomplete_window_cannot_qualify (w : Window) (minimumSamples : Nat)
    (incomplete : w.offered ≠ w.outcomes.length ∨ .pending ∈ w.outcomes) :
    ¬ validWindow minimumSamples w := by
  intro valid
  exact incomplete.elim (fun absent => absent valid.2.1) valid.2.2.1

structure ServiceObjective where
  minimumSamples : Nat
  minimumGoodputPerSecond : Nat
  maxP99Ns : Nat
  maxRefusals : Nat
  maxDeadlines : Nat
  maxCancellations : Nat
  maxOtherFailures : Nat

def meetsObjective (target : ServiceObjective) (w : Window) : Prop :=
  validWindow target.minimumSamples w ∧
    target.minimumGoodputPerSecond * w.elapsedNs ≤ (goodput w.outcomes w.elapsedNs).1 ∧
    (∃ p99, steadyP99 w.outcomes = some p99 ∧ p99 ≤ target.maxP99Ns) ∧
    w.outcomes.count .refused ≤ target.maxRefusals ∧
    w.outcomes.count .deadline ≤ target.maxDeadlines ∧
    w.outcomes.count .cancelled ≤ target.maxCancellations ∧
    w.outcomes.count .failed ≤ target.maxOtherFailures

theorem latency_and_goodput_do_not_waive_deadline_limit (target : ServiceObjective) (w : Window)
    (excess : target.maxDeadlines < w.outcomes.count .deadline) : ¬ meetsObjective target w := by
  intro passed
  exact (Nat.not_le.mpr excess) passed.2.2.2.2.1

structure MeasurementScope where
  candidateTree : String
  workload : String
  profile : String
  offeredRate : Nat
  fixedBudget : Nat
  concurrency : Nat
  environment : String
  deriving DecidableEq

structure ScaleRun where
  vertices : Nat
  connected : Bool
  scope : MeasurementScope
  steadyWindow : Window

def qualifiesScale (a b : ScaleRun) (minimumSamples : Nat) : Prop :=
  a.vertices = 4096 ∧ b.vertices = 32768 ∧ a.connected = true ∧ b.connected = true ∧
    a.scope = b.scope ∧ validWindow minimumSamples a.steadyWindow ∧ validWindow minimumSamples b.steadyWindow

theorem scale_evidence_requires_same_offered_load (a b : ScaleRun) (minimumSamples : Nat)
    (comparable : qualifiesScale a b minimumSamples) : a.scope.offeredRate = b.scope.offeredRate := by
  exact congrArg MeasurementScope.offeredRate comparable.2.2.2.2.1

structure RecoveryProbe where
  scope : Nat
  observedTick : Nat
  ready : Bool
  exactAuthorizedResult : Bool
  stabilized : Bool

def measuredRecoveryTime (scope faultTick : Nat) (probe : RecoveryProbe) : Option Nat :=
  if probe.scope = scope ∧ faultTick ≤ probe.observedTick ∧ probe.ready = true ∧
      probe.exactAuthorizedResult = true ∧ probe.stabilized = true then
    some (probe.observedTick - faultTick)
  else none

theorem readiness_alone_cannot_certify_recovery_time (scope faultTick : Nat) (probe : RecoveryProbe)
    (missing : probe.exactAuthorizedResult = false) :
    measuredRecoveryTime scope faultTick probe = none := by
  simp [measuredRecoveryTime, missing]

theorem wrong_scope_cannot_certify_recovery_time (scope faultTick : Nat) (probe : RecoveryProbe)
    (wrong : probe.scope ≠ scope) :
    measuredRecoveryTime scope faultTick probe = none := by
  simp [measuredRecoveryTime, wrong]

structure AcknowledgementLedger where
  scope : Nat
  complete : Bool
  acknowledged : List Nat

def unverifiedAcknowledgements (scope : Nat) (ledger : AcknowledgementLedger) (verified : List Nat) :
    Option (List Nat) :=
  if ledger.scope = scope ∧ ledger.complete = true then
    some (ledger.acknowledged.filter fun id => !verified.contains id)
  else none

theorem zero_acknowledged_loss_requires_matching_ledger (scope : Nat)
    (ledger : AcknowledgementLedger) (verified : List Nat)
    (zeroLoss : unverifiedAcknowledgements scope ledger verified = some []) :
    ledger.scope = scope ∧ ledger.complete = true ∧
    ∀ id ∈ ledger.acknowledged, id ∈ verified := by
  by_cases complete : ledger.scope = scope ∧ ledger.complete = true
  · refine ⟨complete.1, complete.2, ?_⟩
    have empty : (ledger.acknowledged.filter fun id => !verified.contains id) = [] := by
      simpa [unverifiedAcknowledgements, complete] using zeroLoss
    intro id recorded
    by_cases found : id ∈ verified
    · exact found
    · have unverified : id ∈ ledger.acknowledged.filter (fun id => !verified.contains id) := by
        simp [recorded, found]
      rw [empty] at unverified
      exact False.elim (List.not_mem_nil unverified)
  · simp [unverifiedAcknowledgements, complete] at zeroLoss

end Lantern.Service
