import Std

namespace Lantern.Graph

abbrev Deadline := Option Nat

def liveAt (now : Nat) : Deadline → Bool
  | none => true
  | some endTime => decide (now < endTime)

theorem deadline_exclusive (now : Nat) : liveAt now (some now) = false := by
  simp [liveAt]

theorem expired_stays_expired (earlier later : Nat) (deadline : Deadline)
    (order : earlier ≤ later) (expired : liveAt earlier deadline = false) :
    liveAt later deadline = false := by
  cases deadline with
  | none => simp [liveAt] at expired
  | some endTime =>
    simp only [liveAt, decide_eq_false_iff_not] at expired ⊢
    omega

inductive LogicalValue where
  | float32 (bits : UInt32)
  | float64 (bits : UInt64)
  | int32 (value : Int32)
  | int64 (value : Int64)
  | uint32 (value : UInt32)
  | uint64 (value : UInt64)
  | bool (value : Bool)
  | string (value : String)
  | bytes (value : ByteArray)
  | timestamp (seconds : Int64) (nanos : UInt32)
  | duration (seconds : Int64) (nanos : Int32)
  | explicitNil
  | unset

theorem explicit_nil_and_unset_are_distinct : LogicalValue.explicitNil ≠ LogicalValue.unset := by
  intro h
  cases h

def decodeNilMarker (marker : Bool) : Option LogicalValue :=
  if marker then some .explicitNil else none

theorem explicit_nil_marker_admission :
    decodeNilMarker true = some .explicitNil ∧ decodeNilMarker false = none := by
  exact ⟨rfl, rfl⟩

def vertexValueValid : LogicalValue → Prop
  | .timestamp seconds nanos =>
    -62135596800 ≤ seconds.toInt ∧ seconds.toInt ≤ 253402300799 ∧
      nanos.toNat < 1000000000
  | .duration seconds nanos =>
    -315576000000 ≤ seconds.toInt ∧ seconds.toInt ≤ 315576000000 ∧
      -1000000000 < nanos.toInt ∧ nanos.toInt < 1000000000 ∧
      (0 < seconds.toInt → 0 ≤ nanos.toInt) ∧ (seconds.toInt < 0 → nanos.toInt ≤ 0)
  | _ => True

instance (value : LogicalValue) : Decidable (vertexValueValid value) := by
  cases value <;> unfold vertexValueValid <;> infer_instance

def admitVertexValue (value : LogicalValue) : Option LogicalValue :=
  if vertexValueValid value then some value else none

theorem admitted_value_is_exact (value accepted : LogicalValue) :
    admitVertexValue value = some accepted ↔ vertexValueValid value ∧ value = accepted := by
  by_cases valid : vertexValueValid value <;> simp [admitVertexValue, valid]

theorem invalid_temporal_value_is_refused (seconds : Int64) (timestampNanos : UInt32)
    (durationNanos : Int32) :
    (¬ vertexValueValid (.timestamp seconds timestampNanos) →
      admitVertexValue (.timestamp seconds timestampNanos) = none) ∧
    (¬ vertexValueValid (.duration seconds durationNanos) →
      admitVertexValue (.duration seconds durationNanos) = none) := by
  constructor <;> intro invalid <;> simp [admitVertexValue, invalid]

structure Vertex (Value : Type) where
  value : Value
  deadline : Deadline

structure VertexState (Value : Type) where
  payload : Option (Vertex Value)
  floor : Nat

def VertexState.live (now : Nat) (state : VertexState Value) : Bool :=
  state.payload.any fun vertex => liveAt now vertex.deadline

inductive PutOutcome where
  | appliedAndLive
  | expired
  | conditionNotMet
  | superseded
  deriving DecidableEq

def putVertex (now stamp : Nat) (ifAbsent : Bool) (input : Vertex Value)
    (state : VertexState Value) : VertexState Value × PutOutcome :=
  if ifAbsent && state.live now then (state, .conditionNotMet)
  else if stamp < state.floor then (state, .superseded)
  else if liveAt now input.deadline then (⟨some input, stamp⟩, .appliedAndLive)
  else (⟨none, stamp⟩, .expired)

def deleteVertex (now stamp : Nat) (state : VertexState Value) : VertexState Value × Bool :=
  if stamp < state.floor then (state, false) else (⟨none, stamp⟩, state.live now)

theorem conditional_put_keeps_live_vertex (now stamp : Nat) (input : Vertex Value)
    (state : VertexState Value) (present : state.live now = true) :
    putVertex now stamp true input state = (state, .conditionNotMet) := by
  simp [putVertex, present]

theorem born_expired_put_installs_floor (now stamp : Nat) (input : Vertex Value)
    (state : VertexState Value) (ordered : state.floor ≤ stamp) (expired : liveAt now input.deadline = false) :
    putVertex now stamp false input state = (⟨none, stamp⟩, .expired) := by
  simp [putVertex, Nat.not_lt_of_ge ordered, expired]

theorem stale_vertex_put_keeps_selected_state (now stamp : Nat) (input : Vertex Value)
    (state : VertexState Value) (stale : stamp < state.floor) :
    putVertex now stamp false input state = (state, .superseded) := by
  simp [putVertex, stale]

theorem duplicate_vertex_delete_reports_absence (now stamp : Nat) (state : VertexState Value)
    (ordered : state.floor ≤ stamp) :
    deleteVertex now stamp (deleteVertex now stamp state).1 = (⟨none, stamp⟩, false) := by
  simp [deleteVertex, Nat.not_lt_of_ge ordered, VertexState.live]

-- Each list is one directed Edge bucket. The adapter normalizes HLCs into a
-- total order and supplies the canonical Source order within an equal HLC.
structure Source where
  stamp : Nat
  identity : Option Nat
  weightBits : UInt32
  deadline : Deadline
  deriving DecidableEq

def liveSources (now : Nat) (sources : List Source) : List Source :=
  sources.filter fun source => liveAt now source.deadline

def foldLivePage (step : UInt32 → UInt32 → UInt32) (now : Nat) (initial : UInt32) (sources : List Source) : UInt32 :=
  (liveSources now sources).foldl (fun total source => step total source.weightBits) initial

def foldLive (step : UInt32 → UInt32 → UInt32) (now : Nat) (sources : List Source) : UInt32 :=
  foldLivePage step now 0 sources

theorem page_boundary_preserves_ordered_fold (step : UInt32 → UInt32 → UInt32)
    (now : Nat) (initial : UInt32) (first remaining : List Source) :
    foldLivePage step now initial (first ++ remaining) =
      foldLivePage step now (foldLivePage step now initial first) remaining := by
  simp [foldLivePage, liveSources, List.foldl_append]

def edgeVisible (zero : UInt32 → Bool) (step : UInt32 → UInt32 → UInt32)
    (tailLive headLive : Bool) (now : Nat) (sources : List Source) : Bool :=
  tailLive && headLive && !zero (foldLive step now sources)

theorem dangling_edge_is_hidden (zero : UInt32 → Bool) (step : UInt32 → UInt32 → UInt32)
    (tail head : Bool) (now : Nat) (sources : List Source) (dead : tail = false ∨ head = false) :
    edgeVisible zero step tail head now sources = false := by
  rcases dead with h | h <;> simp [edgeVisible, h]

def resetSources (stamp : Nat) (base : Option Source) (before : List Source) : List Source :=
  base.toList ++ before.filter (fun source => decide (stamp < source.stamp))

theorem accepted_reset_preserves_exact_newer_suffix (stamp : Nat) (base : Option Source)
    (before : List Source) (source : Source) :
    source ∈ resetSources stamp base before ↔ source ∈ base.toList ∨ source ∈ before ∧ stamp < source.stamp := by
  simp [resetSources]

theorem delete_masks_equal_or_older_source (stamp : Nat) (before : List Source)
    (source : Source) (old : source.stamp ≤ stamp) :
    source ∉ resetSources stamp none before := by
  simp [resetSources, Nat.not_lt_of_ge old]

structure RemovedSource where
  identity : Nat
  retainUntil : Nat

def contributionBlocked (now : Nat) (identity : Option Nat) (removed : List RemovedSource) : Bool :=
  removed.any fun marker => identity == some marker.identity && liveAt now (some marker.retainUntil)

structure DeleteMarker where
  stamp : Nat
  retainUntil : Nat

def updateDeleteMarker (incoming retained : DeleteMarker) : DeleteMarker :=
  if incoming.stamp < retained.stamp then retained
  else if incoming.stamp = retained.stamp then
    ⟨incoming.stamp, min retained.retainUntil incoming.retainUntil⟩
  else incoming

theorem equal_delete_replay_cannot_renew_retention (incoming retained : DeleteMarker)
    (equalStamp : incoming.stamp = retained.stamp) :
    (updateDeleteMarker incoming retained).retainUntil ≤ retained.retainUntil := by
  simp [updateDeleteMarker, equalStamp, Nat.min_le_left]

def duplicateSource (now : Nat) : Option Nat → List Source → Bool
  | none, _ => false
  | some identity, sources => (liveSources now sources).any (fun source => source.identity == some identity)

inductive AddDecision where
  | superseded
  | duplicate
  | expired
  | append
  deriving DecidableEq

def addDecision (now floor : Nat) (input : Source) (before : List Source)
    (removed : List RemovedSource) : AddDecision :=
  if input.stamp ≤ floor || contributionBlocked now input.identity removed then .superseded
  else if duplicateSource now input.identity before then .duplicate
  else if liveAt now input.deadline then .append else .expired

theorem add_at_reset_floor_cannot_resurrect (now floor : Nat) (input : Source)
    (before : List Source) (removed : List RemovedSource) (old : input.stamp ≤ floor) :
    addDecision now floor input before removed = .superseded := by
  simp [addDecision, old]

theorem retained_contribution_delete_blocks_delivery (now floor : Nat) (input : Source)
    (before : List Source) (removed : List RemovedSource) (blocked : contributionBlocked now input.identity removed = true) :
    addDecision now floor input before removed = .superseded := by
  simp [addDecision, blocked]

theorem retained_duplicate_is_not_appended (now floor : Nat) (input : Source) (before : List Source)
    (removed : List RemovedSource) (newer : floor < input.stamp)
    (unblocked : contributionBlocked now input.identity removed = false)
    (duplicate : duplicateSource now input.identity before = true) :
    addDecision now floor input before removed = .duplicate := by
  simp [addDecision, Nat.not_le_of_lt newer, unblocked, duplicate]

def removeContribution (identity : Nat) (before : List Source) : List Source :=
  before.filter fun source => source.identity != some identity

theorem contribution_delete_leaves_other_sources (identity : Nat) (before : List Source) (source : Source) :
    source ∈ removeContribution identity before ↔ source ∈ before ∧ source.identity ≠ some identity := by
  simp [removeContribution]

inductive MutationMode where
  | rr
  | ww
  | rw
  | wr
  deriving DecidableEq

structure Grant where
  read : Bool
  write : Bool

def edgeMayMutate (mode : MutationMode) (tail head : Grant) : Bool :=
  match mode with
  | .rr => tail.read && head.read
  | .ww => tail.write && head.write
  | .rw => tail.read && head.write
  | .wr => tail.write && head.read

def edgeMayDisclose (tail head : Grant) : Bool := tail.read && head.read

inductive Disclosure (Result : Type) where
  | handledEffectUndisclosed
  | detailed (result : Result)

def discloseEdge (tail head : Grant) (result : Result) : Disclosure Result :=
  if edgeMayDisclose tail head then .detailed result else .handledEffectUndisclosed

theorem rr_allows_read_grants_to_mutate (tail head : Grant) (tailRead : tail.read = true)
    (headRead : head.read = true) : edgeMayMutate .rr tail head = true := by
  simp [edgeMayMutate, tailRead, headRead]

theorem blind_edge_result_reveals_no_effect (tail head : Grant) (left right : Result)
    (hidden : edgeMayDisclose tail head = false) :
    discloseEdge tail head left = discloseEdge tail head right := by
  simp [discloseEdge, hidden]

-- Only applied operations that carry OFF implicit-endpoint authority can
-- synthesize an endpoint. Existing live endpoints keep their exact payload.
def implicitEndpoint (now : Nat) (allowed : Bool) (fallback : Vertex Value)
    (before : Option (Vertex Value)) : Option (Vertex Value) :=
  if allowed && !(before.any fun vertex => liveAt now vertex.deadline) then some fallback else before

theorem protected_edge_preserves_endpoint (now : Nat) (fallback : Vertex Value) (before : Option (Vertex Value)) :
    implicitEndpoint now false fallback before = before := by
  simp [implicitEndpoint]

theorem implicit_edge_preserves_live_endpoint (now : Nat) (fallback before : Vertex Value)
    (present : liveAt now before.deadline = true) :
    implicitEndpoint now true fallback (some before) = some before := by
  simp [implicitEndpoint, present]

inductive CreateOutcome where
  | createdAndLive
  | edgeExists
  | endpointNotLive
  | expired
  deriving DecidableEq

def createEdge (ha tailLive headLive : Bool) (now floor : Nat) (source : Source) (before : List Source) :
    Option (List Source × CreateOutcome) :=
  if ha then none
  else if !liveAt now source.deadline then some (before, .expired)
  else if !(tailLive && headLive) then some (before, .endpointNotLive)
  else if !(liveSources now before).isEmpty then some (before, .edgeExists)
  else if source.stamp ≤ floor then none
  else some ([source], .createdAndLive)

theorem edge_create_disabled_in_ha (tail head : Bool) (now floor : Nat) (source : Source) (before : List Source) :
    createEdge true tail head now floor source before = none := by
  simp [createEdge]

theorem create_checks_source_liveness_not_fold (now floor : Nat) (source : Source) (before : List Source)
    (live : liveAt now source.deadline = true) (collision : (liveSources now before).isEmpty = false) :
    createEdge false true true now floor source before = some (before, .edgeExists) := by
  simp [createEdge, live, collision]

def planBatch (step : State → Item → Option (State × Output)) (initial : State) : List Item →
    Option (State × List Output)
  | [] => some (initial, [])
  | item :: rest => do
    let (afterItem, output) ← step initial item
    let (afterBatch, outputs) ← planBatch step afterItem rest
    some (afterBatch, output :: outputs)

def applyBatch (step : State → Item → Option (State × Output)) (initial : State)
    (items : List Item) : State × Option (List Output) :=
  match planBatch step initial items with
  | none => (initial, none)
  | some (after, outputs) => (after, some outputs)

theorem refused_batch_leaves_selected_state (step : State → Item → Option (State × Output))
    (initial : State) (items : List Item) (rejected : planBatch step initial items = none) :
    applyBatch step initial items = (initial, none) := by
  simp [applyBatch, rejected]

theorem batch_results_are_index_aligned (step : State → Item → Option (State × Output))
    (initial after : State) (items : List Item) (outputs : List Output)
    (planned : planBatch step initial items = some (after, outputs)) : outputs.length = items.length := by
  induction items generalizing initial after outputs with
  | nil => simp [planBatch] at planned; simp [← planned.2]
  | cons item rest ih =>
    cases itemStep : step initial item with
    | none => simp [planBatch, itemStep] at planned
    | some next =>
      rcases next with ⟨intermediate, first⟩
      cases remainingStep : planBatch step intermediate rest with
      | none => simp [planBatch, itemStep, remainingStep] at planned
      | some done =>
        rcases done with ⟨final, suffix⟩
        simp [planBatch, itemStep, remainingStep] at planned
        rw [← planned.2]
        simp [ih intermediate final suffix remainingStep]

def prefixVictims (scope inRange visible : Key → Bool) (limit : Nat) (ordered : List Key) : List Key :=
  (ordered.filter fun key => scope key && inRange key && visible key).take limit

theorem prefix_victims_are_admitted (scope inRange visible : Key → Bool) (limit : Nat)
    (ordered : List Key) (key : Key) (selected : key ∈ prefixVictims scope inRange visible limit ordered) :
    key ∈ ordered ∧ scope key = true ∧ inRange key = true ∧ visible key = true := by
  have kept := List.mem_of_mem_take selected
  rcases List.mem_filter.mp kept with ⟨present, accepted⟩
  simpa [Bool.and_eq_true, and_assoc] using And.intro present accepted

theorem prefix_victims_respect_limit (scope inRange visible : Key → Bool) (limit : Nat) (ordered : List Key) :
    (prefixVictims scope inRange visible limit ordered).length ≤ limit := by
  simp [prefixVictims, Nat.min_le_left]

end Lantern.Graph
