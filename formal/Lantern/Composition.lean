import Lantern.Durability
import Lantern.Query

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

end Lantern.Composition
