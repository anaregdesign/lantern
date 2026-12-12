import Lantern.Durability
import Lantern.Query
import Lantern.Storage

namespace Lantern.Composition

/-- A read capture has immutable accessors and records the complete durable cut
    that the storage adapter certified for those accessors. -/
structure Capture where
  view : Query.Cut
  witness : Durability.Cut

private def binds (capture : Capture) (visible : Durability.Cut) : Bool :=
  decide (capture.witness = visible ∧ capture.view.generation = visible.generation ∧
    capture.view.revision = visible.revision)

/-- Admit a fresh read against the publication phase, then release only the
    result and charge from that attempt. Older pins have their own lifetimes. -/
def release (phase : Durability.Phase) (capture : Capture) (charged budget : Nat)
    (page : List α) : Except Query.Failure (List α) :=
  match phase.public with
  | none => .error .unavailable
  | some visible => Query.releasePage (binds capture visible) charged budget page

theorem released_page_binds_selected_generation (phase : Durability.Phase) (capture : Capture)
    (charged budget : Nat) (page result : List α)
    (released : release phase capture charged budget page = .ok result) :
    capture.witness = phase.selected ∧ capture.view.generation = phase.selected.generation ∧
      capture.view.revision = phase.selected.revision ∧ charged ≤ budget ∧ result = page := by
  cases publication : phase.public with
  | none => simp [release, publication] at released
  | some visible =>
    have selected : visible = phase.selected := (Durability.publicUsesExactlySelectedCut phase visible publication).symm
    simp only [release, publication, Query.releasePage] at released
    by_cases bound : binds capture visible = true
    · have evidence := of_decide_eq_true (show decide (_ ∧ _ ∧ _) = true from bound)
      by_cases budgetOK : charged ≤ budget
      · have within : ¬ budget < charged := Nat.not_lt_of_ge budgetOK
        simp [bound, within] at released
        exact ⟨evidence.1.trans selected, evidence.2.1.trans (congrArg Durability.Cut.generation selected),
          evidence.2.2.trans (congrArg Durability.Cut.revision selected), budgetOK, released.symm⟩
      · have exceeded := Nat.lt_of_not_ge budgetOK
        simp [bound, exceeded] at released
    · have unbound : binds capture visible = false := Bool.eq_false_iff.mpr bound
      simp [unbound] at released

theorem fenced_selection_cannot_admit_fresh_public_read (physical : Durability.Cut)
    (held : Option Durability.Proposal) (capture : Capture) (charged budget : Nat) (page : List α) :
    release (.fenced physical held) capture charged budget page = .error .unavailable := by
  rfl

theorem opening_cannot_admit_fresh_public_read (physical : Durability.Cut)
    (held : Option Durability.Proposal) (capture : Capture) (charged budget : Nat) (page : List α) :
    release (.opening physical held) capture charged budget page = .error .unavailable := by
  rfl

inductive ManagedGraphStartup where
  | bootstrap
  | reopen
  deriving DecidableEq

/-- Managed startup admits the empty native bootstrap cut or the certified
topology of an existing cut. The admitted plans use durable rows. -/
def managedGraphStartup (revision : Nat) (emptyGraph verifiedTopology : Bool) :
    Option ManagedGraphStartup :=
  if revision = 0 then
    if emptyGraph then some .bootstrap else none
  else if verifiedTopology then some .reopen else none

theorem existing_managed_graph_requires_certified_topology (revision : Nat)
    (existing : revision ≠ 0) (emptyGraph : Bool) :
    managedGraphStartup revision emptyGraph false = none ∧
    managedGraphStartup revision emptyGraph true = some .reopen := by
  simp [managedGraphStartup, existing]

theorem managed_bootstrap_requires_empty_graph (verifiedTopology : Bool) :
    managedGraphStartup 0 false verifiedTopology = none ∧
    managedGraphStartup 0 true verifiedTopology = some .bootstrap := by
  simp [managedGraphStartup]

def edgeStorageRecoveryAllowed (ordered staged empty : Bool) : Bool :=
  ordered || (!staged && empty)

theorem unmarked_edge_recovery_requires_empty_active_cut (staged empty : Bool) :
    edgeStorageRecoveryAllowed false staged empty = true ↔
      staged = false ∧ empty = true := by
  cases staged <;> cases empty <;> decide

/-- A certified decode supplies the same Vertex at both observation times. Only
Lantern's evaluation of the deadline changes while the engine preserves bytes. -/
theorem expiry_changes_logical_visibility_without_removing_storage_row {S : Type}
    (engine : S → Storage.Operation → S × Storage.Observation)
    (visibleRows : S → Option Nat → List (Storage.Bytes × Storage.Bytes))
    (preserves : ∀ state op view,
      visibleRows (engine state (Storage.Maintenance.operation op)).1 view =
        visibleRows state view)
    (state : S) (steps : List Storage.Maintenance) (pin : Nat)
    (cut : Query.Cut) (key : Query.Key) (row : Query.Vertex)
    (physicalRow : Storage.Bytes × Storage.Bytes) (deadline : Nat)
    (stored : physicalRow ∈ visibleRows state (some pin))
    (decoded : cut.vertexRow key = some row)
    (expires : row.expires = some deadline) (before : cut.now < deadline) :
    cut.vertexAt key = some row ∧
      ({cut with now := deadline} : Query.Cut).vertexAt key = none ∧
      physicalRow ∈ visibleRows (Storage.runMaintenance engine state steps) (some pin) := by
  refine ⟨?_, ?_, ?_⟩
  · simp [Query.Cut.vertexAt, Query.liveAt, decoded, expires, before]
  · simp [Query.Cut.vertexAt, decoded, expires, Query.deadline_is_not_live]
  · rwa [Storage.maintenance_preserves_application_input engine visibleRows preserves]

end Lantern.Composition
