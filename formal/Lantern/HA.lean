import Lantern.Durability
import Lantern.Graph
import Lantern.HA.Membership

namespace Lantern.HA

inductive Topology where
  | standalone
  | replicated
  deriving DecidableEq

inductive PublicMode where
  | off
  | oidc
  deriving DecidableEq

structure NodeEvidence where
  selectedGraphVerified : Bool
  draining : Bool
  workloadCurrent : Bool
  authorityCurrent : Bool
  bootstrapped : Bool
  observations : List (Nat × Bool) -- Lag in entries and identical Search fingerprint.

/-- Public application admission and traffic routing have different owners.
Replica lag removes the node from the routing table; each protected operation
still proves its own authority independently of a routing probe. -/
def mayAdmitData (publicMode : PublicMode) (e : NodeEvidence) : Prop :=
  e.selectedGraphVerified = true ∧ e.workloadCurrent = true ∧
    (publicMode = .oidc → e.authorityCurrent = true)

def readyForRouting (topology : Topology) (publicMode : PublicMode)
    (lagLimit : Nat) (e : NodeEvidence) : Prop :=
  mayAdmitData publicMode e ∧ e.draining = false ∧
    (topology = .replicated →
      e.bootstrapped = true ∧ ∀ observation ∈ e.observations,
        observation.1 ≤ lagLimit ∧ observation.2 = true)

theorem ready_requires_verified_graph_and_workload (topology : Topology) (mode : PublicMode)
    (limit : Nat) (e : NodeEvidence) (ready : readyForRouting topology mode limit e) :
    e.selectedGraphVerified = true ∧ e.workloadCurrent = true :=
  ⟨ready.1.1, ready.1.2.1⟩

theorem draining_withdraws_routing (topology : Topology) (mode : PublicMode)
    (limit : Nat) (e : NodeEvidence) (draining : e.draining = true) :
    ¬ readyForRouting topology mode limit e := by
  intro ready
  have notDraining := ready.2.1
  simp [draining] at notDraining

theorem healthy_replication_cannot_replace_oidc_authority (e : NodeEvidence)
    (expired : e.authorityCurrent = false) : ¬ mayAdmitData .oidc e := by
  intro admitted
  have current := admitted.2.2 rfl
  simp [expired] at current

theorem routing_refuses_excess_lag_or_search_mismatch (e : NodeEvidence)
    (mode : PublicMode) (limit : Nat) (observation : Nat × Bool)
    (observed : observation ∈ e.observations)
    (unfit : limit < observation.1 ∨ observation.2 = false) :
    ¬ readyForRouting .replicated mode limit e := by
  intro ready
  obtain ⟨within, matched⟩ := (ready.2.2 rfl).2 observation observed
  rcases unfit with lag | mismatch
  · omega
  · simp [mismatch] at matched

theorem empty_peer_observations_do_not_prove_bootstrap (e : NodeEvidence)
    (mode : PublicMode) (limit : Nat) (pending : e.bootstrapped = false) :
    ¬ readyForRouting .replicated mode limit e := by
  intro ready
  have bootstrapped := (ready.2.2 rfl).1
  simp [pending] at bootstrapped

structure RelayPoint where
  frontier : Nat
  /-- Earliest sequence in an independently verified contiguous suffix.
  An empty suffix begins at frontier + 1. -/
  firstRetained : Nat

inductive Repair where
  | retry
  | current
  | replay
  | snapshot
  deriving DecidableEq

def chooseRepair (localFrontier : Nat) (remote : Option RelayPoint) : Repair :=
  match remote with
  | none => .retry
  | some point =>
    if point.frontier ≤ localFrontier then .current
    else if point.firstRetained ≤ localFrontier + 1 then .replay
    else .snapshot

theorem missing_evidence_cannot_authorize_snapshot (localFrontier : Nat) :
    chooseRepair localFrontier none = .retry := rfl

theorem relay_gap_requires_snapshot (localFrontier : Nat) (remote : RelayPoint)
    (ahead : localFrontier < remote.frontier)
    (gap : localFrontier + 1 < remote.firstRetained) :
    chooseRepair localFrontier (some remote) = .snapshot := by
  simp [chooseRepair, Nat.not_le_of_gt ahead, Nat.not_le_of_gt gap]

/-- EOF and transport success never enter the lag calculation. The local
observation must follow replay and come from the committed Origin owner. -/
def observedLag (remote : RelayPoint) (localFrontier : Nat) : Nat :=
  remote.frontier - localFrontier

theorem partial_replay_retains_lag (remote : RelayPoint) (localFrontier : Nat)
    (remaining : localFrontier < remote.frontier) : 0 < observedLag remote localFrontier := by
  unfold observedLag
  omega

theorem contiguous_committed_replay_decreases_distance (remote : RelayPoint)
    (localFrontier : Nat) (remaining : localFrontier < remote.frontier) :
    observedLag remote (Durability.advanceOrigin localFrontier (localFrontier + 1) true)
      < observedLag remote localFrontier := by
  simp only [Durability.advanceOrigin, and_self, ite_true, observedLag]
  omega

inductive Delivery where
  | next
  | ahead
  | duplicate
  | conflict
  | unprovedOriginal
  deriving DecidableEq

/-- The proposed and retained values identify exact canonical Original bytes
for this Origin sequence. Committed progress alone does not bind those bytes. -/
def classifyDelivery (seq frontier proposed : Nat) (retained : Option Nat) : Delivery :=
  if seq ≤ frontier then
    match retained with
    | none => .unprovedOriginal
    | some original => if original = proposed then .duplicate else .conflict
  else if seq = frontier + 1 then .next else .ahead

theorem frontier_alone_cannot_certify_duplicate (seq frontier proposed : Nat)
    (historical : seq ≤ frontier) :
    classifyDelivery seq frontier proposed none = .unprovedOriginal := by
  simp [classifyDelivery, historical]

theorem different_original_at_committed_sequence_conflicts (seq frontier proposed retained : Nat)
    (historical : seq ≤ frontier) (different : retained ≠ proposed) :
    classifyDelivery seq frontier proposed (some retained) = .conflict := by
  simp [classifyDelivery, historical, different]

structure OriginalIndexWitness where
  generation : Nat
  origin : Nat
  seq : Nat
  position : Nat
  original : Nat
  inverseVerified : Bool
  payloadVerified : Bool

def verifiedOriginal (w : OriginalIndexWitness)
    (generation origin seq firstRetained next : Nat) : Option Nat :=
  if w.generation = generation ∧ w.origin = origin ∧ w.seq = seq ∧
      firstRetained ≤ w.position ∧ w.position < next ∧
      w.inverseVerified = true ∧ w.payloadVerified = true
  then some w.original
  else none

theorem foreign_or_retired_original_cannot_acknowledge (w : OriginalIndexWitness)
    (generation origin seq firstRetained next frontier proposed : Nat)
    (historical : seq ≤ frontier)
    (outside : w.generation ≠ generation ∨ w.position < firstRetained ∨ next ≤ w.position) :
    classifyDelivery seq frontier proposed
      (verifiedOriginal w generation origin seq firstRetained next) = .unprovedOriginal := by
  have invalid : ¬ (w.generation = generation ∧ w.origin = origin ∧ w.seq = seq ∧
      firstRetained ≤ w.position ∧ w.position < next ∧
      w.inverseVerified = true ∧ w.payloadVerified = true) := by
    rintro ⟨same, _, _, after, before, _, _⟩
    rcases outside with foreign | retired | unborn
    · exact foreign same
    · omega
    · omega
  simp [verifiedOriginal, invalid, classifyDelivery, historical]

theorem indexed_original_ack_requires_exact_selected_evidence (w : OriginalIndexWitness)
    (generation origin seq firstRetained next frontier proposed : Nat)
    (ack : classifyDelivery seq frontier proposed
      (verifiedOriginal w generation origin seq firstRetained next) = .duplicate) :
    w.generation = generation ∧ w.origin = origin ∧ w.seq = seq ∧
    firstRetained ≤ w.position ∧ w.position < next ∧ w.inverseVerified = true ∧
    w.payloadVerified = true ∧ seq ≤ frontier ∧ w.original = proposed := by
  by_cases historical : seq ≤ frontier
  · by_cases evidence : w.generation = generation ∧ w.origin = origin ∧ w.seq = seq ∧
        firstRetained ≤ w.position ∧ w.position < next ∧
        w.inverseVerified = true ∧ w.payloadVerified = true
    · by_cases equal : w.original = proposed
      · rcases evidence with ⟨sameGeneration, sameOrigin, sameSeq, after, before, inverse, digest⟩
        exact ⟨sameGeneration, sameOrigin, sameSeq, after, before, inverse, digest, historical, equal⟩
      · simp [classifyDelivery, verifiedOriginal, historical, evidence, equal] at ack
    · simp [classifyDelivery, verifiedOriginal, historical, evidence] at ack
  · simp only [classifyDelivery, ite_eq_right historical] at ack
    split at ack <;> contradiction

/-- The index contains only retained positions. The native scan verifies it
against the physical chain, and every terminal matches the primary frontier. -/
def validIndexedRelayOrigin (index : Nat → Option Nat) (frontier : Nat) : Prop :=
  ∀ seq pos, index seq = some pos →
    seq = frontier ∨ ∃ next, index (seq + 1) = some next ∧ pos < next

theorem indexed_relay_origin_has_no_gap_before_frontier (index : Nat → Option Nat)
    (frontier first pos offset : Nat) (valid : validIndexedRelayOrigin index frontier)
    (starts : index first = some pos) (within : first + offset ≤ frontier) :
    ∃ atOffset, index (first + offset) = some atOffset := by
  induction offset with
  | zero =>
      exact ⟨pos, by simpa using starts⟩
  | succ offset extend =>
      obtain ⟨atOffset, found⟩ := extend (by omega)
      rcases valid (first + offset) atOffset found with terminal | ⟨next, nextFound, _⟩
      · omega
      · exact ⟨next, by simpa [Nat.add_assoc] using nextFound⟩

theorem indexed_relay_origin_cannot_exceed_frontier (index : Nat → Option Nat)
    (frontier tip seq position : Nat) (valid : validIndexedRelayOrigin index frontier)
    (bounded : ∀ s p, index s = some p → p ≤ tip)
    (retained : index seq = some position) : seq ≤ frontier := by
  apply Nat.le_of_not_gt
  intro exceeds
  have extending : ∀ offset, ∃ pos, index (seq + offset) = some pos ∧ position + offset ≤ pos := by
    intro offset
    induction offset with
    | zero => exact ⟨position, by simpa using retained, by simp⟩
    | succ offset step =>
        obtain ⟨pos, found, advanced⟩ := step
        rcases valid (seq + offset) pos found with terminal | ⟨next, nextFound, later⟩
        · omega
        · exact ⟨next, by simpa [Nat.add_assoc] using nextFound, by omega⟩
  obtain ⟨pos, found, advanced⟩ := extending (tip + 1)
  have limited := bounded _ _ found
  omega

def managedStartup (projection relay : Bool) : Bool := projection && relay

theorem startup_admission_requires_durable_projection (relay : Bool) :
    managedStartup false relay = false := rfl

def requiresStagedGraph (managedInstalled projection : Bool) : Bool :=
  managedInstalled || projection

theorem managed_writer_always_requires_staged_publication (projection : Bool) :
    requiresStagedGraph true projection = true := rfl

structure Responder where
  incarnation : Nat
  privateOrigin : Nat
  deriving DecidableEq

structure TailReservation where
  responder : Responder
  capture : Nat
  scope : Nat
  token : Nat
  next : Nat
  deriving DecidableEq

inductive TailState where
  | reserved (proof : TailReservation)
  | attached (proof : TailReservation)
  | drained
  deriving DecidableEq

def claimTail (state : TailState) (request : TailReservation) (memberCurrent : Bool) :
    Option TailState :=
  match state with
  | .reserved proof =>
    if request = proof ∧ memberCurrent = true then some (.attached proof) else none
  | _ => none

theorem replacement_at_same_origin_cannot_claim_tail (proof request : TailReservation)
    (different : request.responder.incarnation ≠ proof.responder.incarnation)
    (current : Bool) : claimTail (.reserved proof) request current = none := by
  have mismatch : request ≠ proof := by
    intro equal
    exact different (congrArg (fun reservation => reservation.responder.incarnation) equal)
  simp [claimTail, mismatch]

theorem tail_claim_requires_exact_capture_and_is_single_use (proof request : TailReservation)
    (current : Bool) (claimed : claimTail (.reserved proof) request current = some (.attached proof)) :
    request = proof ∧ current = true ∧ claimTail (.attached proof) request current = none := by
  have matched : request = proof ∧ current = true := by
    simpa [claimTail] using claimed
  exact ⟨matched.1, matched.2, rfl⟩

/-- One rank represents one exact HLC and its total-order tie breaker. The
admitted event map is single-valued because equal identities require identical
bytes. Each replica computes a maximum over the ranks it actually holds. -/
def latest : List Nat → Nat
  | [] => 0
  | stamp :: rest => max stamp (latest rest)

theorem latest_le (stamps : List Nat) (bound : Nat) :
    latest stamps ≤ bound ↔ ∀ stamp ∈ stamps, stamp ≤ bound := by
  induction stamps with
  | nil => simp [latest]
  | cons head rest ih => simp [latest, Nat.max_le, ih]

theorem lww_converges_after_delivery (left right : List Nat)
    (same : ∀ stamp, stamp ∈ left ↔ stamp ∈ right) :
    latest left = latest right := by
  apply Nat.le_antisymm
  · apply (latest_le left (latest right)).2
    intro stamp member
    exact (latest_le right (latest right)).1 (Nat.le_refl _) stamp ((same stamp).1 member)
  · apply (latest_le right (latest left)).2
    intro stamp member
    exact (latest_le left (latest left)).1 (Nat.le_refl _) stamp ((same stamp).2 member)

theorem lww_replicas_select_same_original {Original : Type}
    (originalAt : Nat → Option Original) (left right : List Nat)
    (same : ∀ stamp, stamp ∈ left ↔ stamp ∈ right) :
    originalAt (latest left) = originalAt (latest right) :=
  congrArg originalAt (lww_converges_after_delivery left right same)

/-- Reduction of a Put/Add/Delete history to its surviving Source set, at one
agreed wall instant. The storage adapter emits those exact Sources in total
(HLC, ContribID) order for Graph's binary32 fold. -/
def survives (present live : Bool) (stamp floor : Nat) : Prop :=
  present = true ∧ live = true ∧ floor < stamp

theorem mixed_history_converges_at_same_cut (left right : List Nat) (present live : Bool)
    (stamp : Nat) (same : ∀ rank, rank ∈ left ↔ rank ∈ right) :
    survives present live stamp (latest left) ↔ survives present live stamp (latest right) := by
  rw [lww_converges_after_delivery left right same]

def visibleDeleteFloor (now deadline stamp : Nat) : Nat :=
  if now < deadline then stamp else 0

theorem retained_delete_suppresses_older_source (now deadline deletion source : Nat)
    (retained : now < deadline) (older : source ≤ deletion) :
    ¬ survives true true source (visibleDeleteFloor now deadline deletion) := by
  intro live
  have after := live.2.2
  simp [visibleDeleteFloor, retained] at after
  omega

theorem elapsed_delete_can_allow_old_source :
    ¬ survives true true 2 (visibleDeleteFloor 4 5 3) ∧
      survives true true 2 (visibleDeleteFloor 5 5 3) := by
  simp [survives, visibleDeleteFloor]

structure HistoryCut where
  generation : Nat
  revision : Nat
  origin : Nat
  deriving DecidableEq

structure CoveredRange where
  cut : HistoryCut
  first : Nat
  last : Nat
  deadline : Nat

inductive HistoryCoverage where
  | unknown
  | coveredByRetainedFloors (range : CoveredRange)
  | verifiedReconciliation (cut : HistoryCut)

/-- The adapter certifies floor coverage against a pinned cut. Reconciliation
can grant a new basis only after that exact cut is actually selected. -/
def canReplayHistory (coverage : HistoryCoverage) (selected : HistoryCut)
    (seq now : Nat) : Prop :=
  match coverage with
  | .unknown => False
  | .coveredByRetainedFloors range =>
    range.cut = selected ∧ range.first ≤ seq ∧ seq ≤ range.last ∧ now < range.deadline
  | .verifiedReconciliation cut => cut = selected

theorem unproved_d4_coverage_cannot_admit_history (selected : HistoryCut) (seq now : Nat) :
    ¬ canReplayHistory .unknown selected seq now :=
  fun admitted => admitted

theorem unselected_reconciliation_cannot_admit_history (candidate selected : HistoryCut) (seq now : Nat)
    (unselected : candidate ≠ selected) :
    ¬ canReplayHistory (.verifiedReconciliation candidate) selected seq now :=
  unselected

theorem elapsed_coverage_cannot_admit_history (range : CoveredRange) (selected : HistoryCut)
    (seq now : Nat) (elapsed : range.deadline ≤ now) :
    ¬ canReplayHistory (.coveredByRetainedFloors range) selected seq now :=
  fun admitted => (Nat.not_lt_of_ge elapsed) admitted.2.2.2

/-- A cell stores the greatest retired HLC in a family and hash bucket.
A collision can only increase that maximum and make the filter stricter. -/
theorem local_d4_retired_stamp_survives_collision (current retired collision replay : Nat)
    (historical : replay ≤ retired) : ¬ max (max current retired) collision < replay :=
  Nat.not_lt_of_ge (Nat.le_trans historical
    (Nat.le_trans (Nat.le_max_right current retired) (Nat.le_max_left (max current retired) collision)))

def selectD4Transfer (predecessor donor normalized : Nat) (verified selected : Bool) : Nat :=
  if verified && selected then max predecessor (max donor normalized) else predecessor

theorem incomplete_d4_transfer_keeps_predecessor (predecessor donor normalized : Nat)
    (selected : Bool) :
    selectD4Transfer predecessor donor normalized false selected = predecessor := by
  simp [selectD4Transfer]

theorem selected_d4_transfer_preserves_known_retirement (predecessor donor normalized : Nat) :
    predecessor ≤ selectD4Transfer predecessor donor normalized true true ∧
    donor ≤ selectD4Transfer predecessor donor normalized true true ∧
    normalized ≤ selectD4Transfer predecessor donor normalized true true := by
  simp only [selectD4Transfer, Bool.and_self, ite_true]
  exact ⟨Nat.le_max_left .., Nat.le_trans (Nat.le_max_left ..) (Nat.le_max_right ..),
    Nat.le_trans (Nat.le_max_right ..) (Nat.le_max_right ..)⟩

/-- Local retirement evidence can reject an ordered replay. The separate
coverage witness still proves admission for the selected cross-publisher cut. -/
def canReplayAfterLocalD4Filter (coverage : HistoryCoverage) (selected : HistoryCut)
    (seq now retired replay : Nat) : Prop :=
  canReplayHistory coverage selected seq now ∧ retired < replay

theorem missing_cross_publisher_d4_coverage_cannot_admit_history (selected : HistoryCut)
    (seq now retired replay : Nat) :
    ¬ canReplayAfterLocalD4Filter .unknown selected seq now retired replay :=
  fun allowed => unproved_d4_coverage_cannot_admit_history selected seq now allowed.1

structure D4Author where
  workload : Nat
  incarnation : Nat
  graphOrigin : Nat
  deriving DecidableEq

structure D4AuthorFence where
  author : D4Author
  epoch : Nat
  sequence : Nat
  hlc : Nat

structure D4ReconciliationCut where
  domain : Nat
  generation : Nat
  revision : Nat
  graphDigest : Nat
  originDigest : Nat
  receiptDigest : Option Nat
  deriving DecidableEq

structure D4CoverageEpoch where
  predecessor : Nat
  epoch : Nat
  cut : D4ReconciliationCut
  predecessorFences : List D4AuthorFence
  writerFences : List D4AuthorFence
  starts : Nat
  deadline : Nat

/-- The selected donor frontier covers the exact durable final point of each
predecessor author. A lease or signature for a different incarnation or
Graph Origin cannot serve as that author's fence. -/
def coversD4Author (fences : List D4AuthorFence) (authorizedFence : D4AuthorFence → Prop)
    (frontier : Nat → Nat × Option Nat) (prior : Nat) (required : D4Author) : Prop :=
  ∃ fence ∈ fences, fence.author = required ∧ fence.epoch = prior ∧ authorizedFence fence ∧
    frontier required.graphOrigin = (fence.sequence, if fence.sequence = 0 then none else some fence.hlc)

def boundedD4Fences (fences : List D4AuthorFence) : Prop :=
  fences.length ≤ 128 ∧ (fences.map fun fence => fence.author.graphOrigin).Nodup

def canSelectD4Epoch (configuredPredecessors : List D4Author)
    (authorizedFence : D4AuthorFence → Prop) (frontier : Nat → Nat × Option Nat)
    (signaturesVerified : Bool) (prior : Nat) (epoch : D4CoverageEpoch)
    (selected : D4ReconciliationCut) : Prop :=
  signaturesVerified = true ∧ epoch.cut = selected ∧ epoch.predecessor = prior ∧ prior < epoch.epoch ∧
    epoch.starts < epoch.deadline ∧ boundedD4Fences epoch.predecessorFences ∧ boundedD4Fences epoch.writerFences ∧
    ∀ required ∈ configuredPredecessors,
      coversD4Author epoch.predecessorFences authorizedFence frontier prior required

theorem missing_predecessor_author_refuses_reconciliation (configured : List D4Author)
    (authorizedFence : D4AuthorFence → Prop) (frontier : Nat → Nat × Option Nat)
    (signed : Bool) (prior : Nat) (epoch : D4CoverageEpoch) (selected : D4ReconciliationCut)
    (missing : D4Author) (required : missing ∈ configured)
    (noFence : ∀ fence, fence.author = missing → ¬ authorizedFence fence) :
    ¬ canSelectD4Epoch configured authorizedFence frontier signed prior epoch selected := by
  rintro ⟨_, _, _, _, _, _, _, all⟩
  obtain ⟨fence, _, author, _, authorized, _⟩ := all missing required
  exact noFence fence author authorized

theorem sequence_only_cut_cannot_cover_d4_fence (fences : List D4AuthorFence)
    (authorizedFence : D4AuthorFence → Prop) (frontier : Nat → Nat × Option Nat)
    (prior sequence : Nat) (author : D4Author) (positive : sequence ≠ 0)
    (sequenceOnly : frontier author.graphOrigin = (sequence, none)) :
    ¬ coversD4Author fences authorizedFence frontier prior author := by
  rintro ⟨fence, _, _, _, _, matchPoint⟩
  have points := sequenceOnly.symm.trans matchPoint
  have seqEqual : sequence = fence.sequence := congrArg Prod.fst points
  have nonzero : fence.sequence ≠ 0 := fun zero => positive (seqEqual.trans zero)
  have stamps := congrArg Prod.snd points
  simp [nonzero] at stamps

theorem selected_d4_fences_have_bounded_count (configured : List D4Author)
    (authorizedFence : D4AuthorFence → Prop) (frontier : Nat → Nat × Option Nat)
    (signed : Bool) (prior : Nat) (epoch : D4CoverageEpoch) (selected : D4ReconciliationCut)
    (allowed : canSelectD4Epoch configured authorizedFence frontier signed prior epoch selected) :
    epoch.predecessorFences.length + epoch.writerFences.length ≤ 256 := by
  obtain ⟨_, _, _, _, _, ⟨predecessor, _⟩, ⟨writer, _⟩, _⟩ := allowed
  omega

inductive D4AuthorCustody where
  | writing (epoch : Nat)
  | frozen (fence : D4AuthorFence)

/-- Restoring graph bytes preserves the separately owned local author fence.
Only a verified, exactly selected successor can release it. -/
def recoverD4AuthorCustody (fence : D4AuthorFence) (restored : D4ReconciliationCut)
    (successor : Option D4CoverageEpoch) (verified : Bool) : D4AuthorCustody :=
  match successor with
  | some epoch =>
    if verified = true ∧ epoch.predecessor = fence.epoch ∧ fence.epoch < epoch.epoch ∧
        epoch.cut = restored then
      .writing epoch.epoch
    else
      .frozen fence
  | none => .frozen fence

theorem restoring_graph_image_preserves_d4_author_fence (fence : D4AuthorFence)
    (restored : D4ReconciliationCut) :
    recoverD4AuthorCustody fence restored none false = .frozen fence := rfl

theorem reopening_d4_author_requires_selected_successor (fence : D4AuthorFence)
    (restored : D4ReconciliationCut) (successor : Option D4CoverageEpoch) (verified : Bool) (resumed : Nat)
    (reopened : recoverD4AuthorCustody fence restored successor verified = .writing resumed) :
    verified = true ∧ ∃ epoch, successor = some epoch ∧ epoch.predecessor = fence.epoch ∧
      fence.epoch < resumed ∧ epoch.epoch = resumed ∧ epoch.cut = restored := by
  cases successor with
  | none => simp [recoverD4AuthorCustody] at reopened
  | some epoch =>
    simp only [recoverD4AuthorCustody] at reopened
    split at reopened
    · rename_i guards
      have sameEpoch := D4AuthorCustody.writing.inj reopened
      exact ⟨guards.1, epoch, rfl, guards.2.1, sameEpoch ▸ guards.2.2.1, sameEpoch, guards.2.2.2⟩
    · cases reopened

/-- Enrollment binds the native Graph image to one independent checkpoint.
The selected image supplies a binding, while the matching checkpoint supplies
its current author state and epoch. -/
def canOpenD4BoundAuthor (binding epoch : Nat)
    (checkpoint : Option (Nat × D4AuthorCustody)) : Prop :=
  checkpoint = some (binding, .writing epoch)

theorem absent_d4_checkpoint_refuses_enrolled_open (binding epoch : Nat) :
    ¬ canOpenD4BoundAuthor binding epoch none := by
  simp [canOpenD4BoundAuthor]

theorem frozen_d4_checkpoint_refuses_enrolled_open (binding epoch : Nat) (fence : D4AuthorFence) :
    ¬ canOpenD4BoundAuthor binding epoch (some (binding, .frozen fence)) := by
  simp [canOpenD4BoundAuthor]

theorem enrolled_d4_open_requires_matching_checkpoint (binding foreign epoch : Nat)
    (different : foreign ≠ binding) :
    ¬ canOpenD4BoundAuthor binding epoch (some (foreign, .writing epoch)) := by
  simp [canOpenD4BoundAuthor, different]

structure GenesisHandoff where
  mode : PublicMode
  explicitRequest : Option (Nat × Nat)
  certificate : Nat
  roster : Nat
  alreadySelected : Option (Nat × Nat)
  signedEmptyCutVerified : Bool
  exactWorkloadCurrent : Bool
  nativeTarget : Nat
  preparedCustody : Option Nat
  starts : Nat
  low : Nat
  high : Nat
  ends : Nat
  activationTimeOwner : Nat
  servingTimeOwner : Nat
  controlTimeOwner : Option Nat

def canSelectPreparedGenesis (e : GenesisHandoff) : Prop :=
  e.explicitRequest = some (e.certificate, e.roster) ∧
    (∀ cut, e.alreadySelected = some cut → cut = (e.certificate, e.roster)) ∧
    e.signedEmptyCutVerified = true ∧ e.exactWorkloadCurrent = true ∧
    e.preparedCustody = some e.nativeTarget ∧
    e.starts ≤ e.low ∧ e.low ≤ e.high ∧ e.high < e.ends ∧
    match e.mode with
    | .off => e.controlTimeOwner = none
    | .oidc => e.controlTimeOwner = some e.activationTimeOwner

def canAdoptPreparedGenesis (e : GenesisHandoff) (custodyActive : Bool) : Prop :=
  canSelectPreparedGenesis e ∧ custodyActive = true ∧ e.activationTimeOwner = e.servingTimeOwner

theorem prepared_genesis_requires_exact_request_and_workload (e : GenesisHandoff)
    (selected : canSelectPreparedGenesis e) :
    e.explicitRequest = some (e.certificate, e.roster) ∧ e.exactWorkloadCurrent = true ∧
      (∀ cut, e.alreadySelected = some cut → cut = (e.certificate, e.roster)) := by
  obtain ⟨requested, unchanged, _, workload, _⟩ := selected
  exact ⟨requested, workload, unchanged⟩

theorem prepared_genesis_carries_one_time_owner_into_serving (e : GenesisHandoff)
    (custodyActive : Bool) (adopted : canAdoptPreparedGenesis e custodyActive) :
    custodyActive = true ∧ e.activationTimeOwner = e.servingTimeOwner :=
  adopted.2

theorem prepared_genesis_custody_binds_exact_native_target (e : GenesisHandoff)
    (selected : canSelectPreparedGenesis e) :
    e.preparedCustody = some e.nativeTarget :=
  selected.2.2.2.2.1

theorem prepared_oidc_genesis_reuses_provisioned_control_time (e : GenesisHandoff)
    (custodyActive : Bool) (mode : e.mode = .oidc)
    (adopted : canAdoptPreparedGenesis e custodyActive) :
    e.controlTimeOwner = some e.servingTimeOwner := by
  obtain ⟨⟨_, _, _, _, _, _, _, _, owner⟩, _, shared⟩ := adopted
  rw [mode] at owner
  exact owner.trans (congrArg some shared)

structure OIDCReceiptPreparation where
  requested : Bool
  graphTarget : Nat
  initializedGraph : Nat
  expectedReceipt : Nat × Nat
  initializedReceipt : Nat × Nat
  qualifiedLow : Nat
  qualifiedHigh : Nat
  persistedHighWater : Nat
  controlTimeOwner : Nat
  receiptTimeOwner : Nat

def canCompleteOIDCReceiptPreparation (e : OIDCReceiptPreparation) : Prop :=
  e.requested = true ∧ e.initializedGraph = e.graphTarget ∧
    e.initializedReceipt = e.expectedReceipt ∧ e.controlTimeOwner = e.receiptTimeOwner ∧
    0 < e.qualifiedLow ∧ e.qualifiedLow ≤ e.qualifiedHigh ∧ e.persistedHighWater = e.qualifiedHigh

theorem oidc_receipt_preparation_persists_the_same_qualified_upper_bound (e : OIDCReceiptPreparation)
    (completed : canCompleteOIDCReceiptPreparation e) :
    e.initializedGraph = e.graphTarget ∧ e.initializedReceipt = e.expectedReceipt ∧
      e.controlTimeOwner = e.receiptTimeOwner ∧ 0 < e.persistedHighWater ∧
      e.persistedHighWater = e.qualifiedHigh := by
  obtain ⟨_, target, receipt, owner, low, interval, high⟩ := completed
  exact ⟨target, receipt, owner, high.symm ▸ (Nat.lt_of_lt_of_le low interval), high⟩

def canSignD4AuthorFence (exactCut verifiedRelay settled : Bool) : Prop :=
  exactCut = true ∧ verifiedRelay = true ∧ settled = true

theorem unverified_relay_refuses_d4_author_fence (settled : Bool) :
    ¬ canSignD4AuthorFence true false settled := by
  simp [canSignD4AuthorFence]

structure D4NativeSelectionPoint where
  generation : Nat
  revision : Nat
  rows : Nat
  deriving DecidableEq

/-- The native transaction retains its generation. Its reservation and both
terminal custody checkpoints bind the exact preimage and prepared target. -/
def canSelectD4AuthorIntent (before target : D4NativeSelectionPoint)
    (refusal commit : Option D4NativeSelectionPoint) (intentFlushed liveAtSelection : Bool) : Prop :=
  intentFlushed = true ∧ liveAtSelection = true ∧
  before.generation = target.generation ∧ target.revision = before.revision + 1 ∧
  refusal = some before ∧ commit = some target

def canAcknowledgeD4AuthorIntent (target : D4NativeSelectionPoint)
    (selected settled : Option D4NativeSelectionPoint) : Prop :=
  selected = some target ∧ settled = some target

theorem lost_authority_refuses_d4_selection_after_intent (before target : D4NativeSelectionPoint)
    (refusal commit : Option D4NativeSelectionPoint) :
    ¬ canSelectD4AuthorIntent before target refusal commit true false := by
  simp [canSelectD4AuthorIntent]

theorem d4_original_selection_binds_exact_prepared_checkpoints (before target : D4NativeSelectionPoint)
    (refusal commit : Option D4NativeSelectionPoint) (intentFlushed liveAtSelection : Bool)
    (selected : canSelectD4AuthorIntent before target refusal commit intentFlushed liveAtSelection) :
    before.generation = target.generation ∧ target.revision = before.revision + 1 ∧
    refusal = some before ∧ commit = some target :=
  selected.2.2

theorem unsettled_d4_author_intent_cannot_acknowledge (target : D4NativeSelectionPoint) :
    ¬ canAcknowledgeD4AuthorIntent target (some target) none := by
  simp [canAcknowledgeD4AuthorIntent]

theorem d4_original_acknowledgment_cannot_substitute_another_cut
    (target observed : D4NativeSelectionPoint) (settled : Option D4NativeSelectionPoint)
    (different : observed ≠ target) : ¬ canAcknowledgeD4AuthorIntent target (some observed) settled :=
  fun ack => different (Option.some.inj ack.1)

structure D4PreparedSelection where
  predecessor : D4NativeSelectionPoint
  successor : D4NativeSelectionPoint
  certificate : Nat

def mayResumeD4Selection (plan : D4PreparedSelection)
    (selected staged : D4NativeSelectionPoint) (certificate : Nat) (checkpoint : Option D4NativeSelectionPoint) : Prop :=
  selected = plan.predecessor ∧ staged = plan.successor ∧ certificate = plan.certificate ∧
  checkpoint = some plan.successor

def mayActivateD4Selection (plan : D4PreparedSelection)
    (selected : D4NativeSelectionPoint) (certificate : Nat) (currentProof : Bool)
    (checkpoint : Option D4NativeSelectionPoint) : Prop :=
  selected = plan.successor ∧ certificate = plan.certificate ∧ currentProof = true ∧
  checkpoint = some plan.successor

theorem d4_prepared_selector_cannot_substitute_rebuilt_rows (plan : D4PreparedSelection)
    (selected staged : D4NativeSelectionPoint) (certificate : Nat) (checkpoint : Option D4NativeSelectionPoint)
    (different : staged.rows ≠ plan.successor.rows) :
    ¬ mayResumeD4Selection plan selected staged certificate checkpoint :=
  fun allowed => different (congrArg D4NativeSelectionPoint.rows allowed.2.1)

theorem d4_prepared_predecessor_stays_fenced (plan : D4PreparedSelection)
    (certificate : Nat) (proof : Bool) (checkpoint : Option D4NativeSelectionPoint)
    (changed : plan.predecessor ≠ plan.successor) :
    ¬ mayActivateD4Selection plan plan.predecessor certificate proof checkpoint :=
  fun allowed => changed allowed.1

theorem d4_exact_native_selector_still_requires_current_proof (plan : D4PreparedSelection)
    (checkpoint : Option D4NativeSelectionPoint) :
    ¬ mayActivateD4Selection plan plan.successor plan.certificate false checkpoint := by
  simp [mayActivateD4Selection]

theorem d4_successor_requires_prepared_checkpoint (plan : D4PreparedSelection) :
    ¬ mayResumeD4Selection plan plan.predecessor plan.successor plan.certificate none ∧
      ¬ mayActivateD4Selection plan plan.successor plan.certificate true none := by
  simp [mayResumeD4Selection, mayActivateD4Selection]

structure ReceiptEpochPolicy where
  epoch : Nat
  fingerprint : Durability.Bytes
  deriving DecidableEq

structure StoppedReceiptFence where
  author : Nat
  frozen : D4NativeSelectionPoint
  profile : ReceiptEpochPolicy
  highWater : Nat
  deriving DecidableEq

structure StoppedReceiptDonorBinding where
  predecessorCertificate : Nat
  successorCertificate : Nat
  predecessor : ReceiptEpochPolicy
  successor : ReceiptEpochPolicy
  frozen : D4NativeSelectionPoint
  /-- Source Graph coordinates and the digest of the canonical staged rows. -/
  staged : D4NativeSelectionPoint
  member : Nat
  fences : List StoppedReceiptFence
  artifact : Nat
  deriving DecidableEq

structure StoppedReceiptPlan where
  donor : StoppedReceiptDonorBinding
  predecessor : D4NativeSelectionPoint
  successor : D4NativeSelectionPoint
  highWater : Nat
  deriving DecidableEq

structure StoppedReceiptOriginal where
  original : Durability.Original
  resource : Durability.Bytes
  deadline : Nat
  deriving DecidableEq

structure StoppedReceiptCut where
  native : D4NativeSelectionPoint
  profile : ReceiptEpochPolicy
  highWater : Nat
  active : List StoppedReceiptOriginal
  retired : List StoppedReceiptOriginal

def StoppedReceiptCut.originals (cut : StoppedReceiptCut) : List StoppedReceiptOriginal :=
  cut.active ++ cut.retired

/-- A logical view of the ordered merge. The epoch and operation key coalesces
equal rows, and prevents conflicting rows from occupying one retired slot. -/
def exactRetiredReceiptProjection (highWater : Nat)
    (retired input : List StoppedReceiptOriginal) : Prop :=
  (retired.map (fun row => (row.original.identity.epoch, row.original.identity.operation))).Nodup ∧
    ∀ row, row ∈ retired ↔ row ∈ input.filter (fun row => highWater < row.deadline)

structure StoppedReceiptEvidence where
  /-- Certified predecessor fences, donor and operator signatures, and full artifact. -/
  authenticatedDonor : Option StoppedReceiptDonorBinding
  donorFrozen : StoppedReceiptCut
  donorStaged : StoppedReceiptCut
  localFrozen : StoppedReceiptCut
  localStaged : StoppedReceiptCut
  predecessorAuthors : List Nat
  localAuthor : Nat
  frozen : Bool
  pendingOriginal : Option Nat
  currentAuthority : Bool
  qualifiedLower : Nat
  prepared : Option StoppedReceiptPlan
  configured : ReceiptEpochPolicy
  /-- Exact durable reservation and the allocator's issuance state before it. -/
  reservedEpoch : Option Nat
  previouslyIssued : Nat → Prop

def StoppedReceiptEvidence.predecessorOriginals (e : StoppedReceiptEvidence) :
    List StoppedReceiptOriginal :=
  e.localFrozen.originals ++ e.donorFrozen.originals

/-- Separate native cuts and profile bindings keep the stopped transition
outside ordinary same-epoch Snapshot or restart admission. Receipt lists are
logical streams rather than an in-memory representation. -/
structure CanSelectStoppedReceiptEpoch (plan : StoppedReceiptPlan) (e : StoppedReceiptEvidence) : Prop where
  donor : e.authenticatedDonor = some plan.donor
  donorFrozen : e.donorFrozen.native = plan.donor.frozen
  donorStaged : e.donorStaged.native = plan.donor.staged
  donorGeneration : plan.donor.frozen.generation = plan.donor.staged.generation
  donorRevision : plan.donor.frozen.revision = plan.donor.staged.revision
  donorPredecessor : e.donorFrozen.profile = plan.donor.predecessor
  donorSuccessor : e.donorStaged.profile = plan.donor.successor
  frozen : e.frozen = true
  settled : e.pendingOriginal = none
  authority : e.currentAuthority = true
  localFrozen : e.localFrozen.native = plan.predecessor
  localStaged : e.localStaged.native = plan.successor
  advancesGeneration : plan.predecessor.generation < plan.successor.generation
  localPredecessor : e.localFrozen.profile = plan.donor.predecessor
  localSuccessor : e.localStaged.profile = plan.donor.successor
  donorFence : ⟨plan.donor.member, e.donorFrozen.native, e.donorFrozen.profile,
    e.donorFrozen.highWater⟩ ∈ plan.donor.fences
  receiverFence : ⟨e.localAuthor, e.localFrozen.native, e.localFrozen.profile,
    e.localFrozen.highWater⟩ ∈ plan.donor.fences
  fenceAuthors : plan.donor.fences.map StoppedReceiptFence.author = e.predecessorAuthors
  oneFencePerAuthor : e.predecessorAuthors.Nodup
  allFences : ∀ fence ∈ plan.donor.fences,
    fence.profile = plan.donor.predecessor ∧ fence.highWater ≤ plan.highWater
  qualifiedClock : plan.highWater ≤ e.qualifiedLower
  prepared : e.prepared = some plan
  configured : e.configured = plan.donor.successor
  reserved : e.reservedEpoch = some plan.donor.successor.epoch
  fresh : ¬ e.previouslyIssued plan.donor.successor.epoch
  previous : e.previouslyIssued plan.donor.predecessor.epoch
  previousOriginal : ∀ row ∈ e.predecessorOriginals, e.previouslyIssued row.original.identity.epoch
  donorHighWater : e.donorStaged.highWater = plan.highWater
  receiverHighWater : e.localStaged.highWater = plan.highWater
  donorEmptyActive : e.donorStaged.active = []
  receiverEmptyActive : e.localStaged.active = []
  donorRetires : exactRetiredReceiptProjection plan.highWater e.donorStaged.retired e.donorFrozen.originals
  receiverRetires : exactRetiredReceiptProjection plan.highWater e.localStaged.retired e.predecessorOriginals

theorem stopped_receipt_handoff_anchors_donor_to_source
    (plan : StoppedReceiptPlan) (e : StoppedReceiptEvidence)
    (selected : CanSelectStoppedReceiptEpoch plan e) :
    e.donorFrozen.native.generation = e.donorStaged.native.generation ∧
      e.donorFrozen.native.revision = e.donorStaged.native.revision ∧
      e.donorStaged.highWater ≤ e.qualifiedLower := by
  rw [selected.donorFrozen, selected.donorStaged, selected.donorHighWater]
  exact ⟨selected.donorGeneration, selected.donorRevision, selected.qualifiedClock⟩

theorem stopped_receipt_handoff_binds_profiles_and_conserves_original
    (plan : StoppedReceiptPlan) (e : StoppedReceiptEvidence)
    (selected : CanSelectStoppedReceiptEpoch plan e) (row : StoppedReceiptOriginal)
    (previous : row ∈ e.predecessorOriginals) (live : plan.highWater < row.deadline) :
    e.localFrozen.profile = plan.donor.predecessor ∧
      e.localStaged.profile = plan.donor.successor ∧
      e.localFrozen.highWater ≤ e.localStaged.highWater ∧
      (∀ fence ∈ plan.donor.fences, fence.highWater ≤ e.localStaged.highWater) ∧
      e.localStaged.active = [] ∧ row ∈ e.localStaged.retired ∧
      row.original.identity.epoch ≠ plan.donor.successor.epoch := by
  have retained := (selected.receiverRetires.2 row).2 (by simp [previous, live])
  have distinct : row.original.identity.epoch ≠ plan.donor.successor.epoch := by
    intro same
    exact selected.fresh (same ▸ selected.previousOriginal row previous)
  have clock := (selected.allFences _ selected.receiverFence).2
  have frozenClocks (fence : StoppedReceiptFence) (included : fence ∈ plan.donor.fences) :
      fence.highWater ≤ e.localStaged.highWater :=
    selected.receiverHighWater.symm ▸ (selected.allFences fence included).2
  exact ⟨selected.localPredecessor, selected.localSuccessor,
    selected.receiverHighWater.symm ▸ clock, frozenClocks, selected.receiverEmptyActive, retained, distinct⟩

theorem stopped_receipt_handoff_retires_exact_in_horizon_union
    (plan : StoppedReceiptPlan) (e : StoppedReceiptEvidence)
    (selected : CanSelectStoppedReceiptEpoch plan e) (row : StoppedReceiptOriginal) :
    row ∈ e.localStaged.retired ↔ row ∈ e.predecessorOriginals ∧ e.localStaged.highWater < row.deadline := by
  simpa [selected.receiverHighWater] using selected.receiverRetires.2 row

theorem stopped_receipt_handoff_refuses_pending_or_changed_inputs
    (plan : StoppedReceiptPlan) (e : StoppedReceiptEvidence)
    (invalid : e.pendingOriginal ≠ none ∨ e.authenticatedDonor ≠ some plan.donor ∨
      e.prepared ≠ some plan ∨ e.configured = plan.donor.predecessor) :
    ¬ CanSelectStoppedReceiptEpoch plan e := by
  intro selected
  rcases invalid with pending | artifact | checkpoint | predecessor
  · exact pending selected.settled
  · exact artifact selected.donor
  · exact checkpoint selected.prepared
  · have sameEpoch := congrArg ReceiptEpochPolicy.epoch (predecessor.symm.trans selected.configured)
    exact selected.fresh (sameEpoch ▸ selected.previous)

def mayServeStoppedReceiptSuccessor (plan : StoppedReceiptPlan) (selected : D4NativeSelectionPoint)
    (configured : ReceiptEpochPolicy) (settled : Option StoppedReceiptPlan) (currentProof : Bool) : Prop :=
  selected = plan.successor ∧ configured = plan.donor.successor ∧ settled = some plan ∧ currentProof = true

theorem stopped_receipt_handoff_requires_exact_settled_successor
    (plan : StoppedReceiptPlan) (e : StoppedReceiptEvidence) (prepared : CanSelectStoppedReceiptEpoch plan e)
    (settled : Option StoppedReceiptPlan) (currentProof : Bool) :
    ¬ mayServeStoppedReceiptSuccessor plan plan.predecessor e.configured settled currentProof ∧
      ¬ mayServeStoppedReceiptSuccessor plan plan.successor e.configured none currentProof := by
  constructor
  · intro served
    have sameGeneration := congrArg D4NativeSelectionPoint.generation served.1
    exact (Nat.ne_of_lt prepared.advancesGeneration) sameGeneration
  · simp [mayServeStoppedReceiptSuccessor]

inductive D4NativeOutcome where
  | unapplied
  | committed
  | uncertain

def maySettleD4Refusal (plan : D4PreparedSelection) (selected : D4NativeSelectionPoint)
    (ownsAttempt : Bool) (outcome : D4NativeOutcome) : Prop :=
  ownsAttempt = true ∧ outcome = .unapplied ∧ selected = plan.predecessor

theorem d4_live_refusal_settles_exact_predecessor (plan : D4PreparedSelection)
    (selected : D4NativeSelectionPoint) (outcome : D4NativeOutcome) :
    maySettleD4Refusal plan selected true outcome ↔ outcome = .unapplied ∧ selected = plan.predecessor := by
  simp [maySettleD4Refusal]

theorem d4_reopened_predecessor_cannot_settle_refusal (plan : D4PreparedSelection)
    (outcome : D4NativeOutcome) :
    ¬ maySettleD4Refusal plan plan.predecessor false outcome := by
  simp [maySettleD4Refusal]

structure D4PredecessorPin where
  domain : Nat
  epoch : Nat
  certificateDigest : Nat
  rosterDigest : Nat
  deriving DecidableEq

/-- The reviewed pin comes from local operator authority. The authenticated
predecessor resolver supplies `observed` and its exact `predecessorAuthors`.
`successorVerified` covers the signed rosters, all fences and exact donor
cut. `emptyBoundBootstrap` certifies the initial native cut and Unenrolled
checkpoint. This predicate prepares selection; activation remains separate. -/
def canPrepareD4FirstAuthority (pinned observed referenced : D4PredecessorPin)
    (predecessorAuthors : List D4Author) (enrolled certified : D4Author)
    (firstSeq : Nat) (donorPoint : Nat × Option Nat)
    (emptyBoundBootstrap successorVerified : Bool) : Prop :=
  observed = pinned ∧ referenced = pinned ∧ successorVerified = true ∧
    emptyBoundBootstrap = true ∧ certified = enrolled ∧ firstSeq = 1 ∧ donorPoint = (0, none) ∧
    ∀ previous ∈ predecessorAuthors,
      previous.workload ≠ enrolled.workload ∧ previous.graphOrigin ≠ enrolled.graphOrigin

theorem d4_first_authority_rejects_substituted_predecessor_or_reused_identity
    (pinned observed referenced : D4PredecessorPin) (previous : List D4Author)
    (enrolled certified : D4Author) (firstSeq : Nat) (point : Nat × Option Nat)
    (emptyBoundBootstrap successorVerified : Bool)
    (conflict : observed ≠ pinned ∨ referenced ≠ pinned ∨
      ∃ old ∈ previous, old.workload = enrolled.workload ∨ old.graphOrigin = enrolled.graphOrigin) :
    ¬ canPrepareD4FirstAuthority pinned observed referenced previous enrolled certified firstSeq point
      emptyBoundBootstrap successorVerified := by
  rintro ⟨observedPin, referencedPin, _, _, _, _, _, unused⟩
  rcases conflict with substituted | substituted | ⟨old, present, member | origin⟩
  · exact substituted observedPin
  · exact substituted referencedPin
  · exact (unused old present).1 member
  · exact (unused old present).2 origin

theorem d4_first_authority_requires_sequence_one_and_absent_donor_origin
    (pinned observed referenced : D4PredecessorPin) (previous : List D4Author)
    (enrolled certified : D4Author) (firstSeq : Nat) (point : Nat × Option Nat)
    (emptyBoundBootstrap successorVerified : Bool)
    (prepared : canPrepareD4FirstAuthority pinned observed referenced previous enrolled certified firstSeq point
      emptyBoundBootstrap successorVerified) :
    firstSeq = 1 ∧ point = (0, none) := by
  obtain ⟨_, _, _, _, _, first, absent, _⟩ := prepared
  exact ⟨first, absent⟩

structure D4CoveredOriginal where
  author : D4Author
  epoch : Nat
  sequence : Nat
  deleteDeadline : Option Nat

/-- The writer verifies the selected epoch and its own authenticated author
binding. The trusted interval is wholly within the certified coverage. -/
def canAdmitD4EpochOriginal (active : D4CoverageEpoch) (selected : D4ReconciliationCut)
    (verifiedAuthor : D4Author) (fence : D4AuthorFence) (low high : Nat) (original : D4CoveredOriginal) : Prop :=
  active.cut = selected ∧ original.epoch = active.epoch ∧ original.author = verifiedAuthor ∧
    fence ∈ active.writerFences ∧ fence.epoch = active.epoch ∧ fence.author = verifiedAuthor ∧
    fence.sequence < original.sequence ∧ active.starts ≤ low ∧ low ≤ high ∧ high < active.deadline ∧
    match original.deleteDeadline with
    | none => True
    | some deadline => active.deadline ≤ deadline

theorem admitted_d4_epoch_binds_exact_graph_origin (active : D4CoverageEpoch)
    (selected : D4ReconciliationCut) (author : D4Author) (fence : D4AuthorFence) (low high : Nat)
    (original : D4CoveredOriginal) (admitted : canAdmitD4EpochOriginal active selected author fence low high original) :
    original.author.graphOrigin = fence.author.graphOrigin ∧ fence ∈ active.writerFences := by
  obtain ⟨_, _, originalAuthor, selectedFence, _, fenceAuthor, _⟩ := admitted
  exact ⟨congrArg D4Author.graphOrigin (originalAuthor.trans fenceAuthor.symm), selectedFence⟩

theorem expired_or_stale_d4_epoch_refuses_original (active : D4CoverageEpoch)
    (selected : D4ReconciliationCut) (author : D4Author) (fence : D4AuthorFence) (low high : Nat)
    (original : D4CoveredOriginal) (invalid : active.deadline ≤ high ∨ original.epoch ≠ active.epoch) :
    ¬ canAdmitD4EpochOriginal active selected author fence low high original := by
  rintro ⟨_, epoch, _, _, _, _, _, _, _, before, _⟩
  rcases invalid with elapsed | stale
  · exact (Nat.not_lt_of_ge elapsed) before
  · exact stale epoch

theorem accepted_d4_delete_deadline_covers_trusted_interval (active : D4CoverageEpoch)
    (selected : D4ReconciliationCut) (author : D4Author) (fence : D4AuthorFence) (low high deadline : Nat)
    (original : D4CoveredOriginal) (isDelete : original.deleteDeadline = some deadline)
    (admitted : canAdmitD4EpochOriginal active selected author fence low high original) :
    high < deadline := by
  obtain ⟨_, _, _, _, _, _, _, _, _, before, covers⟩ := admitted
  rw [isDelete] at covers
  exact Nat.lt_of_lt_of_le before covers

inductive CreateOriginalRoute where
  | local (topology : Topology)
  | peer

/-- Successful local Create still publishes under the selected D4 author.
The canonical Create effect carries no Delete deadline or peer admission. -/
def canAdmitCreateOriginal (route : CreateOriginalRoute) (active : D4CoverageEpoch)
    (selected : D4ReconciliationCut) (author : D4Author) (fence : D4AuthorFence)
    (low high : Nat) (original : D4CoveredOriginal) : Prop :=
  match route with
  | .local .standalone => original.deleteDeadline = none ∧
      canAdmitD4EpochOriginal active selected author fence low high original
  | .local .replicated | .peer => False

theorem create_original_requires_local_d4_admission (active : D4CoverageEpoch)
    (selected : D4ReconciliationCut) (author : D4Author) (fence : D4AuthorFence)
    (low high : Nat) (original : D4CoveredOriginal) :
    (canAdmitCreateOriginal (.local .standalone) active selected author fence low high original ↔
      original.deleteDeadline = none ∧ canAdmitD4EpochOriginal active selected author fence low high original) ∧
    ¬ canAdmitCreateOriginal (.local .replicated) active selected author fence low high original ∧
    ¬ canAdmitCreateOriginal .peer active selected author fence low high original := by
  simp [canAdmitCreateOriginal]

structure DataCohort where
  revision : Nat
  roster : Nat
  deriving DecidableEq

structure DataLeaseCut where
  version : Nat
  cohort : DataCohort

/-- Both cuts have passed signature and domain checks. The durable data lease
version and independent cohort revision must advance without rollback. -/
def canAdvanceDataLease (prior next : DataLeaseCut) : Prop :=
  prior.version < next.version ∧
    (prior.cohort = next.cohort ∨ prior.cohort.revision < next.cohort.revision)

theorem same_cohort_renewal_preserves_data_authority (prior next : DataLeaseCut)
    (advance : canAdvanceDataLease prior next) (sameRevision : prior.cohort.revision = next.cohort.revision) :
    next.cohort = prior.cohort := by
  rcases advance.2 with sameCohort | newCohort
  · exact sameCohort.symm
  · omega

theorem advanced_lease_cannot_roll_back_cohort (prior next : DataLeaseCut)
    (rollback : next.cohort.revision < prior.cohort.revision) : ¬ canAdvanceDataLease prior next := by
  rintro ⟨_, sameCohort | newCohort⟩
  · exact (Nat.ne_of_lt rollback) (congrArg DataCohort.revision sameCohort.symm)
  · omega

/-- The bounded trailer binds the donor's actual certified pin, canonical
records and tail reservation to one current history certificate. -/
structure D4LiveSnapshotSeal where
  certificate : Nat
  cohort : DataCohort
  signer : Membership.Incarnation
  generation : Nat
  revision : Nat
  normalizedAt : Nat
  recordsDigest : Nat
  tail : TailReservation
  deriving DecidableEq

structure D4LiveSnapshotCoverage where
  certificate : Nat
  cohort : DataCohort
  interval : Membership.Lease

def canNormalizeD4LiveCapture (coverage : D4LiveSnapshotCoverage)
    (sample : Membership.TimeInterval) (normalizeAt : Nat) : Prop :=
  coverage.interval.covers sample 0 ∧ normalizeAt = sample.low

theorem d4_live_capture_keeps_current_epoch_delete_floor
    (coverage : D4LiveSnapshotCoverage) (sample : Membership.TimeInterval)
    (normalizeAt deadline stamp : Nat) (retained : coverage.interval.expires ≤ deadline)
    (allowed : canNormalizeD4LiveCapture coverage sample normalizeAt) :
    visibleDeleteFloor normalizeAt deadline stamp = stamp := by
  obtain ⟨⟨ordered, _, upper⟩, atLower⟩ := allowed
  have below : normalizeAt < deadline := by omega
  simp [visibleDeleteFloor, below]

/-- `capture` comes from the counted image after complete framing and EOF.
`verified` is the exact claim authenticated by the donor proof. The live
branch consumes the original admission and continues the selected interval. -/
def canVerifyD4LiveSnapshot (coverage : D4LiveSnapshotCoverage) (capture : D4LiveSnapshotSeal)
    (verified : Option D4LiveSnapshotSeal) (response : Membership.Admission) (responseCohort : DataCohort)
    (current : Membership.SelectedRoster) (time : Membership.TimeInterval) (elapsed : Nat) : Prop :=
  verified = some capture ∧ capture.signer = response.member ∧
    capture.certificate = coverage.certificate ∧ capture.cohort = coverage.cohort ∧ responseCohort = coverage.cohort ∧
    coverage.interval.starts ≤ capture.normalizedAt ∧ capture.normalizedAt ≤ time.high ∧
    response.canContinue current time elapsed ∧ coverage.interval.covers time 0

theorem d4_live_snapshot_refuses_unproved_bytes_or_changed_authority
    (coverage : D4LiveSnapshotCoverage) (capture : D4LiveSnapshotSeal) (verified : Option D4LiveSnapshotSeal)
    (response : Membership.Admission) (responseCohort : DataCohort) (current : Membership.SelectedRoster)
    (time : Membership.TimeInterval) (elapsed : Nat)
    (invalid : verified ≠ some capture ∨ capture.signer ≠ response.member ∨
      capture.certificate ≠ coverage.certificate ∨ capture.cohort ≠ coverage.cohort ∨
      responseCohort ≠ coverage.cohort ∨ time.high < capture.normalizedAt) :
    ¬ canVerifyD4LiveSnapshot coverage capture verified response responseCohort current time elapsed := by
  rintro ⟨exactSeal, sameSigner, sameCertificate, sameCohort, sameResponseCohort, _, sampled, _, _⟩
  rcases invalid with differentBytes | differentSigner | differentCertificate | differentCohort | movedResponse | futureSample
  · exact differentBytes exactSeal
  · exact differentSigner sameSigner
  · exact differentCertificate sameCertificate
  · exact differentCohort sameCohort
  · exact movedResponse sameResponseCohort
  · exact Nat.not_lt_of_ge sampled futureSample

theorem d4_live_snapshot_retains_coverage_and_response_deadlines
    (coverage : D4LiveSnapshotCoverage) (capture : D4LiveSnapshotSeal) (verified : Option D4LiveSnapshotSeal)
    (response : Membership.Admission) (responseCohort : DataCohort) (current : Membership.SelectedRoster)
    (time : Membership.TimeInterval) (elapsed : Nat)
    (allowed : canVerifyD4LiveSnapshot coverage capture verified response responseCohort current time elapsed) :
    time.high < coverage.interval.expires ∧ time.high < response.originalWindow.expires ∧
      elapsed < response.originalLifetime := by
  obtain ⟨_, _, _, _, _, _, _, retained, interval⟩ := allowed
  exact ⟨by simpa using interval.2.2, Membership.renewalCannotExtendOriginalAdmission response current time elapsed retained⟩

structure D4LiveAuthorWitness where
  origin : Nat
  lastSequence : Nat
  lastHLC : Option Nat
  original : Option Nat
  receiptEpoch : Option Nat
  deriving DecidableEq

/-- The independent intent owns both verified native cuts. Each prepared
checkpoint binds its exact settlement cut. The disk adapter establishes
durability before providing those bindings. -/
def maySelectD4LiveRepair (coverage : D4LiveSnapshotCoverage) (exact : D4PreparedSelection)
    (persisted : Option D4PreparedSelection) (refusalCheckpoint commitCheckpoint : Option D4NativeSelectionPoint)
    (before after : D4LiveAuthorWitness)
    (provedCapture : Prop) : Prop :=
  provedCapture ∧ persisted = some exact ∧ exact.certificate = coverage.certificate ∧
    exact.predecessor.generation < exact.successor.generation ∧
    exact.successor.revision = exact.predecessor.revision + 1 ∧ before = after ∧
    refusalCheckpoint = some exact.predecessor ∧ commitCheckpoint = some exact.successor

theorem d4_live_repair_requires_same_author_and_exact_persisted_cuts
    (coverage : D4LiveSnapshotCoverage) (exact : D4PreparedSelection) (persisted : Option D4PreparedSelection)
    (refusalCheckpoint commitCheckpoint : Option D4NativeSelectionPoint)
    (before after : D4LiveAuthorWitness) (provedCapture : Prop)
    (allowed : maySelectD4LiveRepair coverage exact persisted refusalCheckpoint commitCheckpoint before after provedCapture) :
    persisted = some exact ∧ exact.certificate = coverage.certificate ∧
      exact.predecessor.generation < exact.successor.generation ∧ exact.successor.revision = exact.predecessor.revision + 1 ∧
      before.origin = after.origin ∧ before.lastSequence = after.lastSequence ∧
      before.lastHLC = after.lastHLC ∧ before.original = after.original ∧ before.receiptEpoch = after.receiptEpoch := by
  obtain ⟨_, exactCuts, sameCertificate, advancedGeneration, advancedRevision, sameAuthor, _⟩ := allowed
  cases sameAuthor
  exact ⟨exactCuts, sameCertificate, advancedGeneration, advancedRevision, rfl, rfl, rfl, rfl, rfl⟩

theorem d4_live_repair_requires_both_prepared_checkpoints
    (coverage : D4LiveSnapshotCoverage) (exact : D4PreparedSelection) (persisted : Option D4PreparedSelection)
    (refusalCheckpoint commitCheckpoint : Option D4NativeSelectionPoint)
    (before after : D4LiveAuthorWitness) (provedCapture : Prop)
    (allowed : maySelectD4LiveRepair coverage exact persisted refusalCheckpoint commitCheckpoint before after provedCapture) :
    refusalCheckpoint = some exact.predecessor ∧ commitCheckpoint = some exact.successor := by
  obtain ⟨_, _, _, _, _, _, settlements⟩ := allowed
  exact settlements

structure D4AuthorLease where
  cohort : DataCohort
  author : D4Author
  starts : Nat
  deadline : Nat

def canAdmitRelayedD4Original (active : D4CoverageEpoch) (selected : D4ReconciliationCut)
    (cohort : DataCohort) (lease : D4AuthorLease) (issuer : D4Author) (signatureVerified : Bool) (fence : D4AuthorFence)
    (low high : Nat) (original : D4CoveredOriginal) : Prop :=
  signatureVerified = true ∧ lease.cohort = cohort ∧ lease.starts ≤ low ∧ high < lease.deadline ∧
    canAdmitD4EpochOriginal active selected issuer fence low high original

theorem unsigned_or_changed_cohort_cannot_relay_d4_original (active : D4CoverageEpoch)
    (selected : D4ReconciliationCut) (cohort : DataCohort) (lease : D4AuthorLease) (issuer : D4Author) (signed : Bool)
    (fence : D4AuthorFence) (low high : Nat) (original : D4CoveredOriginal)
    (unverified : signed = false ∨ lease.cohort ≠ cohort) :
    ¬ canAdmitRelayedD4Original active selected cohort lease issuer signed fence low high original := by
  rintro ⟨signature, cohortMatches, _⟩
  rcases unverified with unsigned | changed
  · simp [unsigned] at signature
  · exact changed cohortMatches

theorem missed_withdrawal_cannot_reuse_prior_data_authority (active : D4CoverageEpoch)
    (selected : D4ReconciliationCut) (prior : DataCohort) (recoveredLease : D4AuthorLease)
    (issuer : D4Author) (signed : Bool) (fence : D4AuthorFence) (low high : Nat) (original : D4CoveredOriginal)
    (readded : prior.revision < recoveredLease.cohort.revision) :
    ¬ canAdmitRelayedD4Original active selected prior recoveredLease issuer signed fence low high original := by
  apply unsigned_or_changed_cohort_cannot_relay_d4_original
  exact Or.inr (fun reused => (Nat.ne_of_lt readded) (congrArg DataCohort.revision reused.symm))

theorem current_roster_lease_does_not_extend_d4_coverage (active : D4CoverageEpoch)
    (selected : D4ReconciliationCut) (cohort : DataCohort) (lease : D4AuthorLease) (issuer : D4Author) (signed : Bool)
    (fence : D4AuthorFence) (low high : Nat) (original : D4CoveredOriginal) (expired : active.deadline ≤ high) :
    ¬ canAdmitRelayedD4Original active selected cohort lease issuer signed fence low high original :=
  fun ⟨_, _, _, _, admitted⟩ =>
    expired_or_stale_d4_epoch_refuses_original active selected issuer fence low high original
      (Or.inl expired) admitted

theorem admitted_relay_binds_issuer_independently_of_hop (active : D4CoverageEpoch)
    (selected : D4ReconciliationCut) (cohort : DataCohort) (lease : D4AuthorLease)
    (issuer : D4Author) (signed : Bool) (fence : D4AuthorFence) (low high : Nat)
    (original : D4CoveredOriginal)
    (admitted : canAdmitRelayedD4Original active selected cohort lease issuer signed fence low high original) :
    original.author = issuer ∧ lease.cohort = cohort := by
  obtain ⟨_, hopCohort, _, _, _, _, signedAuthor, _⟩ := admitted
  exact ⟨signedAuthor, hopCohort⟩

structure D4RetainedRecord where
  originalDigest : Nat
  authorProof : Nat
  receiverProjection : Nat

/-- A receiver may change its local projection while preserving the exact
originating evidence used by storage verification and replay. -/
def reprojectD4Record (record : D4RetainedRecord) (projection : Nat) : D4RetainedRecord :=
  {record with receiverProjection := projection}

theorem relay_reprojection_preserves_signed_original (record : D4RetainedRecord) (projection : Nat) :
    (reprojectD4Record record projection).originalDigest = record.originalDigest ∧
    (reprojectD4Record record projection).authorProof = record.authorProof := by
  exact ⟨rfl, rfl⟩

structure D4GenesisNativeCut where
  graphRows : Nat
  originRows : Nat
  relayEntries : Nat
  receiptResults : Nat
  retiredFloors : Nat

def canActivateD4Genesis (cut : D4GenesisNativeCut) (certificate : Nat)
    (selected : Option Nat) (signedWholeCohort : Bool) : Prop :=
  cut = ⟨0, 0, 0, 0, 0⟩ ∧ selected = some certificate ∧ signedWholeCohort = true

theorem d4_genesis_refuses_existing_history (cut : D4GenesisNativeCut) (certificate : Nat)
    (selected : Option Nat) (signed : Bool) (nonempty : cut ≠ ⟨0, 0, 0, 0, 0⟩) :
    ¬ canActivateD4Genesis cut certificate selected signed :=
  fun allowed => nonempty allowed.1

theorem d4_genesis_retry_requires_same_selected_certificate (cut : D4GenesisNativeCut)
    (first second : Nat) (signed : Bool)
    (allowed : canActivateD4Genesis cut second (some first) signed) : first = second :=
  Option.some.inj allowed.2.1

def canSignD4ReceiptGenesis (profile : ReceiptEpochPolicy) (candidate : Nat)
    (initialIssuance : Option (ReceiptEpochPolicy × Nat)) (verifiedDonor : Bool) : Prop :=
  initialIssuance = some (profile, candidate) ∧ verifiedDonor = true

theorem d4_receipt_genesis_signs_the_exact_reserved_candidate
    (profile issued : ReceiptEpochPolicy) (candidate reserved : Nat) (donor : Bool)
    (signed : canSignD4ReceiptGenesis profile candidate (some (issued, reserved)) donor) :
    issued = profile ∧ reserved = candidate := by
  exact Prod.mk.inj (Option.some.inj signed.1)

def canActivateD4ReceiptGenesis (cut : D4GenesisNativeCut) (certificate : Nat)
    (selected : Option Nat) (signedWholeCohort : Bool)
    (signed configured native : ReceiptEpochPolicy) : Prop :=
  canActivateD4Genesis cut certificate selected signedWholeCohort ∧ signed = configured ∧ configured = native

theorem d4_receipt_genesis_activation_binds_the_exact_profile
    (cut : D4GenesisNativeCut) (certificate : Nat) (selected : Option Nat) (authority : Bool)
    (signed configured native : ReceiptEpochPolicy)
    (activated : canActivateD4ReceiptGenesis cut certificate selected authority signed configured native) :
    signed = native := activated.2.1.trans activated.2.2

theorem reconciled_d4_replay_keeps_predecessor_and_current_origin (configured : List D4Author)
    (authorizedFence : D4AuthorFence → Prop) (frontier : Nat → Nat × Option Nat)
    (signed : Bool) (prior : Nat) (active : D4CoverageEpoch) (selected : D4ReconciliationCut)
    (required verifiedAuthor : D4Author) (member : required ∈ configured) (fence : D4AuthorFence)
    (low high : Nat)
    (original : D4CoveredOriginal)
    (allowed : canSelectD4Epoch configured authorizedFence frontier signed prior active selected ∧
      canAdmitD4EpochOriginal active selected verifiedAuthor fence low high original) :
    coversD4Author active.predecessorFences authorizedFence frontier prior required ∧
      original.epoch = active.epoch ∧ original.author.graphOrigin = fence.author.graphOrigin ∧
      fence ∈ active.writerFences :=
  by
    obtain ⟨_, _, _, _, _, _, _, covers⟩ := allowed.1
    exact ⟨covers required member, allowed.2.2.1,
      admitted_d4_epoch_binds_exact_graph_origin active selected verifiedAuthor fence low high original allowed.2⟩

/-- A local commit changes its own observed frontier; the network schedules
remote delivery separately. This witness rules out cross-node read-your-write
under immediate successful failover in the async topology. -/
theorem local_success_allows_a_stale_peer :
    Durability.advanceOrigin 0 1 true = 1 ∧ observedLag ⟨1, 1⟩ 0 = 1 := by decide

def canRetryAt (original target : Nat) (continuity : Bool) : Prop :=
  target = original ∧ continuity = true

theorem failover_to_another_endpoint_is_status_only (original target : Nat) (continuity : Bool)
    (changed : target ≠ original) : ¬ canRetryAt original target continuity :=
  fun allowed => changed allowed.1

structure NodeReplacement where
  oldOriginFenced : Bool
  sameNodeID : Bool
  backup : Durability.Backup

def sameEpochRestart (r : NodeReplacement) : Prop :=
  r.oldOriginFenced = true ∧ r.sameNodeID = true ∧ r.backup.preservesReceiptEpoch

theorem stale_backup_or_live_old_origin_cannot_reactivate_epoch (r : NodeReplacement)
    (invalid : r.oldOriginFenced = false ∨ r.backup.independentFinalCut ≠ some r.backup.image) :
    ¬ sameEpochRestart r := by
  intro restart
  rcases invalid with unfenced | stale
  · have fenced := restart.1
    simp [unfenced] at fenced
  · exact Durability.receiptEpochRequiresIndependentlyWitnessedCut r.backup stale restart.2.2

structure OriginFloor where
  node : Nat
  sequence : Nat
  clock : Nat

/-- The independent witness establishes the final old issuer's floor. The
recovered state binds the same Origin and holds a non-rewound preimage. -/
def canRebindOrigin (oldFenced : Bool) (recovered : OriginFloor)
    (final : Option OriginFloor) : Prop :=
  oldFenced = true ∧ ∃ witnessed, final = some witnessed ∧
    witnessed.node = recovered.node ∧ witnessed.sequence ≤ recovered.sequence ∧
    witnessed.clock ≤ recovered.clock

theorem missing_final_origin_witness_cannot_authorize_rebind (fenced : Bool)
    (recovered : OriginFloor) : ¬ canRebindOrigin fenced recovered none := by
  simp [canRebindOrigin]

theorem fenced_origin_cannot_rebind_with_older_sequence (recovered final : OriginFloor)
    (rewound : recovered.sequence < final.sequence) :
    ¬ canRebindOrigin true recovered (some final) := by
  intro eligibility
  obtain ⟨witnessed, equal, _, sequence, _⟩ := eligibility.2
  have exact := Option.some.inj equal
  subst witnessed
  omega

structure NativePeerStartup where
  peerCount : Nat
  initializedGraphVerified : Bool
  scheduledPointAvailable : Bool
  custodyConfigured : Bool
  binding : Nat
  epoch : Nat
  checkpoint : Option (Nat × D4AuthorCustody)
  workloadEpoch : Option Nat
  durableOrigin : Nat
  assertedOrigin : Option Nat
  freshReceipt : Bool

/-- Every native listener owns the same authority contract, including one-member
cohorts. Startup certifies an existing cut and may check an asserted Origin. -/
def canStartNativePeer (e : NativePeerStartup) : Prop :=
  e.initializedGraphVerified = true ∧ e.custodyConfigured = true ∧
    canOpenD4BoundAuthor e.binding e.epoch e.checkpoint ∧ e.workloadEpoch = some e.epoch ∧
    (∀ claimed, e.assertedOrigin = some claimed → claimed = e.durableOrigin) ∧ e.freshReceipt = false

theorem native_peer_start_requires_bound_custody (e : NativePeerStartup)
    (refused : e.custodyConfigured = false ∨ e.checkpoint = none ∨ e.workloadEpoch ≠ some e.epoch ∨
      ∃ other, e.assertedOrigin = some other ∧ other ≠ e.durableOrigin) :
    ¬ canStartNativePeer e := by
  rintro ⟨_, configured, bound, workload, origin, _⟩
  rcases refused with missing | absent | foreign | ⟨other, asserted, different⟩
  · simp [missing] at configured
  · exact absent_d4_checkpoint_refuses_enrolled_open e.binding e.epoch (absent ▸ bound)
  · exact foreign workload
  · exact different (origin other asserted)

theorem native_peer_start_refuses_fresh_receipts_and_unverified_graph (e : NativePeerStartup)
    (refused : e.freshReceipt = true ∨ e.initializedGraphVerified = false) :
    ¬ canStartNativePeer e := by
  rintro ⟨verified, _, _, _, _, existing⟩
  rcases refused with fresh | unverified
  · simp [fresh] at existing
  · simp [unverified] at verified

structure ReceiptCohortSelection where
  certificate : Nat
  roster : Nat
  epoch : Nat
  policy : Nat
  deriving DecidableEq

structure ReceiptCohortMember where
  node : Nat
  origin : Nat
  selection : ReceiptCohortSelection
  nativeReady : Bool

inductive AcquisitionPhase where
  | initialize
  | resume
  deriving DecidableEq

structure ConfiguredSourceOwner where
  phase : AcquisitionPhase
  node : Nat
  attempts : Nat
  writes : Nat
  installations : Nat
  terminalSuccess : Bool

def configuredSourceOwnerOrder : List (AcquisitionPhase × Nat) :=
  [(.initialize, 1), (.initialize, 2), (.initialize, 3), (.resume, 1), (.resume, 2), (.resume, 3)]

def configuredSourceOwnerBudget (owners : List ConfiguredSourceOwner) : Prop :=
  owners.map (fun owner => (owner.phase, owner.node)) = configuredSourceOwnerOrder ∧
    (∀ owner ∈ owners, owner.terminalSuccess = true ∧ 0 < owner.installations ∧
      owner.installations ≤ owner.writes ∧ owner.writes ≤ owner.attempts) ∧
    (owners.map (·.attempts)).sum ≤ 12 ∧ (owners.map (·.writes)).sum ≤ 12

theorem configured_source_budget_has_six_owners (owners : List ConfiguredSourceOwner)
    (budget : configuredSourceOwnerBudget owners) :
    owners.length = 6 ∧ (owners.map (·.attempts)).sum ≤ 12 ∧ (owners.map (·.writes)).sum ≤ 12 := by
  obtain ⟨order, _, attempts, writes⟩ := budget
  refine ⟨?_, attempts, writes⟩
  simpa [configuredSourceOwnerOrder] using congrArg List.length order

def canQualifyConfiguredReceiptCohort (configuredSource sdkWirePassed : Bool)
    (selection : ReceiptCohortSelection) (members : List ReceiptCohortMember)
    (owners : List ConfiguredSourceOwner) : Prop :=
  configuredSource = true ∧ sdkWirePassed = true ∧ members.map (·.node) = [1, 2, 3] ∧
    (members.map (·.origin)).Nodup ∧
    (∀ member ∈ members, member.nativeReady = true ∧ member.selection = selection) ∧
    configuredSourceOwnerBudget owners

theorem configured_receipt_qualification_requires_one_native_cohort_and_six_owners
    (configuredSource sdkWirePassed : Bool) (selection : ReceiptCohortSelection)
    (members : List ReceiptCohortMember) (owners : List ConfiguredSourceOwner)
    (qualified : canQualifyConfiguredReceiptCohort configuredSource sdkWirePassed selection members owners) :
    configuredSource = true ∧ (members.map (·.origin)).Nodup ∧
      (∀ member ∈ members, member.nativeReady = true ∧ member.selection = selection) ∧
      owners.length = 6 ∧ (owners.map (·.attempts)).sum ≤ 12 ∧ (owners.map (·.writes)).sum ≤ 12 := by
  obtain ⟨source, _, _, distinct, same, budget⟩ := qualified
  exact ⟨source, distinct, same, configured_source_budget_has_six_owners owners budget⟩

structure OIDCGraphOnlyMember where
  node : Nat
  origin : Nat
  certificate : Nat
  roster : Nat
  nativeReady : Bool
  authenticatedPrivateGraphOnly : Bool
  publicReceiptDisabled : Bool

def canQualifyOIDCConfiguredGraphOnlyCohort (configuredSource graphRoundTrip : Bool)
    (certificate roster : Nat) (members : List OIDCGraphOnlyMember)
    (owners : List ConfiguredSourceOwner) : Prop :=
  configuredSource = true ∧ graphRoundTrip = true ∧ members.map (·.node) = [1, 2, 3] ∧
    (members.map (·.origin)).Nodup ∧
    (∀ member ∈ members, member.nativeReady = true ∧ 0 < member.origin ∧ member.certificate = certificate ∧
      member.roster = roster ∧ member.authenticatedPrivateGraphOnly = true ∧
      member.publicReceiptDisabled = true) ∧
    configuredSourceOwnerBudget owners

theorem oidc_configured_graph_only_requires_signed_cohort_and_six_owners
    (configuredSource graphRoundTrip : Bool) (certificate roster : Nat)
    (members : List OIDCGraphOnlyMember) (owners : List ConfiguredSourceOwner)
    (qualified : canQualifyOIDCConfiguredGraphOnlyCohort configuredSource graphRoundTrip certificate roster members owners) :
    configuredSource = true ∧ graphRoundTrip = true ∧ (members.map (·.origin)).Nodup ∧
      (∀ member ∈ members, 0 < member.origin ∧ member.certificate = certificate ∧ member.roster = roster ∧
        member.authenticatedPrivateGraphOnly = true ∧ member.publicReceiptDisabled = true) ∧
      owners.length = 6 ∧ (owners.map (·.attempts)).sum ≤ 12 ∧ (owners.map (·.writes)).sum ≤ 12 := by
  obtain ⟨source, roundTrip, _, distinct, memberEvidence, budget⟩ := qualified
  refine ⟨source, roundTrip, distinct, ?_, configured_source_budget_has_six_owners owners budget⟩
  intro member included
  exact (memberEvidence member included).2

structure OFFConfiguredReceiptMember where
  native : ReceiptCohortMember
  initializedOrigin : Nat
  qualifiedUpperMillis : Nat
  selectedHighWaterMillis : Nat
  privateReceiptFormat : Bool
  publicReceiptDisabled : Bool
  publicReceiptIdentityExposed : Bool

def canQualifyOFFConfiguredReceiptCohort (configuredSource graphRoundTrip : Bool)
    (selection : ReceiptCohortSelection) (members : List OFFConfiguredReceiptMember)
    (owners : List ConfiguredSourceOwner) : Prop :=
  canQualifyConfiguredReceiptCohort configuredSource graphRoundTrip selection (members.map (·.native)) owners ∧
    ∀ member ∈ members, member.initializedOrigin = member.native.origin ∧
      0 < member.qualifiedUpperMillis ∧ member.qualifiedUpperMillis ≤ member.selectedHighWaterMillis ∧
      member.privateReceiptFormat = true ∧ member.publicReceiptDisabled = true ∧
      member.publicReceiptIdentityExposed = false

theorem off_configured_receipt_qualification_preserves_stopped_origin_and_clock
    (configuredSource graphRoundTrip : Bool) (selection : ReceiptCohortSelection)
    (members : List OFFConfiguredReceiptMember) (owners : List ConfiguredSourceOwner)
    (qualified : canQualifyOFFConfiguredReceiptCohort configuredSource graphRoundTrip selection members owners)
    (member : OFFConfiguredReceiptMember) (included : member ∈ members) :
    member.initializedOrigin = member.native.origin ∧
      member.qualifiedUpperMillis ≤ member.selectedHighWaterMillis := by
  obtain ⟨origin, _, clock, _, _, _⟩ := qualified.2 member included
  exact ⟨origin, clock⟩

theorem off_configured_receipt_qualification_checks_both_wire_surfaces
    (configuredSource graphRoundTrip : Bool) (selection : ReceiptCohortSelection)
    (members : List OFFConfiguredReceiptMember) (owners : List ConfiguredSourceOwner)
    (qualified : canQualifyOFFConfiguredReceiptCohort configuredSource graphRoundTrip selection members owners)
    (member : OFFConfiguredReceiptMember) (included : member ∈ members) :
    graphRoundTrip = true ∧ member.privateReceiptFormat = true ∧
      member.publicReceiptDisabled = true ∧ member.publicReceiptIdentityExposed = false := by
  obtain ⟨_, _, _, privateFormat, disabled, identity⟩ := qualified.2 member included
  exact ⟨qualified.1.2.1, privateFormat, disabled, identity⟩

end Lantern.HA
