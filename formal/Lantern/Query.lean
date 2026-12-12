import Std

namespace Lantern.Query

/-- A namespace is the selected logical graph. The wire protocol does not take
a namespace selector from an untrusted Data key. -/
structure Key where
  namespaceId : Nat
  logical : String
  deriving DecidableEq, Repr

structure Access where
  namespaceId : Nat
  readAllowed : String → Bool

def Access.allows (access : Access) (key : Key) : Bool :=
  decide (key.namespaceId = access.namespaceId) && access.readAllowed key.logical

theorem allows_never_crosses_namespace (access : Access) (key : Key)
    (allowed : access.allows key = true) : key.namespaceId = access.namespaceId := by
  simpa [Access.allows] using (Bool.and_eq_true_iff.mp allowed).1

/-- A selected row has immutable contents. An absent payload can represent an
existence-only vertex, independently of absence of the row. -/
structure Vertex where
  version : Nat
  payload : Option String
  expires : Option Nat
  deriving DecidableEq, Repr

def liveAt (now : Nat) (expires : Option Nat) : Bool :=
  match expires with
  | none => true
  | some deadline => decide (now < deadline)

theorem deadline_is_not_live (deadline : Nat) :
    liveAt deadline (some deadline) = false := by
  simp [liveAt]

structure Edge where
  tail : Key
  head : Key
  hasNonzeroFold : Bool
  expires : Option Nat
  deriving DecidableEq, Repr

/-- One certified graph revision with one observation instant. Row and Edge
lookup are extensional interfaces over the pinned cut. -/
structure Cut where
  generation : Nat
  revision : Nat
  now : Nat
  vertexRow : Key → Option Vertex
  edgeRow : Key → Key → Option Edge

def Cut.vertexAt (cut : Cut) (key : Key) : Option Vertex :=
  (cut.vertexRow key).filter (fun row => liveAt cut.now row.expires)

def Cut.liveVertex (cut : Cut) (key : Key) : Bool :=
  (cut.vertexAt key).isSome

def Cut.edgeAt (cut : Cut) (tail head : Key) : Option Edge :=
  if cut.liveVertex tail && cut.liveVertex head then
    (cut.edgeRow tail head).filter
      (fun edge => decide (edge.tail = tail) && decide (edge.head = head) &&
        (edge.hasNonzeroFold && liveAt cut.now edge.expires))
  else none

inductive Failure where
  | permissionDenied
  | invalidCursor
  | staleCursor
  | unavailable
  | indexIncomplete
  | resourceExhausted
  deriving DecidableEq, Repr

/-- All identities are admitted as a batch, including those that turn out to
be missing. Each resulting list slot records the lookup at that position. -/
def getVertices (access : Access) (cut : Cut) (keys : List Key) :
    Except Failure (List (Option Vertex)) :=
  if keys.all access.allows then .ok (keys.map cut.vertexAt)
  else .error .permissionDenied

def getEdges (access : Access) (cut : Cut) (pairs : List (Key × Key)) :
    Except Failure (List (Option Edge)) :=
  if pairs.all (fun (tail, head) => access.allows tail && access.allows head) then
    .ok (pairs.map (fun (tail, head) => cut.edgeAt tail head))
  else .error .permissionDenied

theorem denied_vertex_hides_presence (access : Access) (keys : List Key) (key : Key)
    (requested : key ∈ keys) (denied : access.allows key = false) (cut : Cut) :
    getVertices access cut keys = .error .permissionDenied := by
  unfold getVertices
  split
  next allowed =>
    have read := List.all_eq_true.mp allowed key requested
    simp [denied] at read
  next => rfl

theorem denied_endpoint_hides_edge_presence (access : Access) (pairs : List (Key × Key))
    (tail head : Key) (requested : (tail, head) ∈ pairs)
    (denied : access.allows tail = false ∨ access.allows head = false) (cut : Cut) :
    getEdges access cut pairs = .error .permissionDenied := by
  unfold getEdges
  split
  next allowed =>
    have read := List.all_eq_true.mp allowed (tail, head) requested
    rcases denied with denied | denied <;> simp [denied] at read
  next => rfl

theorem authorized_batch_preserves_positions (access : Access) (cut : Cut) (keys : List Key)
    (allowed : keys.all access.allows = true) :
    ∃ slots, getVertices access cut keys = .ok slots ∧ slots.length = keys.length ∧
      ∀ (i : Nat) key, keys[i]? = some key → slots[i]? = some (cut.vertexAt key) := by
  refine ⟨keys.map cut.vertexAt, ?_, by simp, ?_⟩
  · simp [getVertices, allowed]
  · intro i key atKey
    simp [atKey]

theorem authorized_edge_batch_preserves_positions (access : Access) (cut : Cut)
    (pairs : List (Key × Key))
    (allowed : pairs.all (fun (tail, head) => access.allows tail && access.allows head) = true) :
    ∃ slots, getEdges access cut pairs = .ok slots ∧ slots.length = pairs.length ∧
      ∀ (i : Nat) tail head, pairs[i]? = some (tail, head) → slots[i]? = some (cut.edgeAt tail head) := by
  refine ⟨pairs.map (fun (tail, head) => cut.edgeAt tail head), ?_, by simp, ?_⟩
  · simp [getEdges, allowed]
  · intro i tail head atPair
    simp [atPair]

theorem nil_vertex_is_present (cut : Cut) (key : Key) (version : Nat)
    (stored : cut.vertexRow key = some ⟨version, none, none⟩) :
    cut.vertexAt key = some ⟨version, none, none⟩ := by
  simp [Cut.vertexAt, stored, liveAt]

theorem edge_point_requires_live_endpoints (cut : Cut) (tail head : Key) (edge : Edge)
    (found : cut.edgeAt tail head = some edge) :
    cut.liveVertex tail = true ∧ cut.liveVertex head = true := by
  unfold Cut.edgeAt at found
  split at found
  next visible => exact Bool.and_eq_true_iff.mp visible
  next => contradiction

theorem zero_fold_is_absent_from_public_edge_read (cut : Cut) (tail head : Key)
    (edge : Edge) (stored : cut.edgeRow tail head = some edge)
    (zeroFold : edge.hasNonzeroFold = false) : cut.edgeAt tail head = none := by
  unfold Cut.edgeAt
  split
  next => simp [stored, zeroFold]
  next => rfl

def vertexCandidate (access : Access) (cut : Cut) (queryPrefix : String) (key : Key) : Bool :=
  access.allows key && cut.liveVertex key && queryPrefix.isPrefixOf key.logical

def vertexCount (access : Access) (cut : Cut) (queryPrefix : String) (catalog : List Key) : Nat :=
  (catalog.filter (vertexCandidate access cut queryPrefix)).length

inductive Direction where
  | ascending
  | descending
  deriving DecidableEq, Repr

def strictlyBeyond (direction : Direction) (boundary : Option String) (key : Key) : Bool :=
  match direction, boundary with
  | _, none => true
  | .ascending, some previous => decide (previous < key.logical)
  | .descending, some previous => decide (key.logical < previous)

/-- A page starts from the selected cut's ordered index. Complete reads continue
strictly beyond the cursor key within that call's own cut. -/
def scanPage (access : Access) (cut : Cut) (queryPrefix : String) (direction : Direction)
    (boundary : Option String) (limit : Nat) (orderedCatalog : List Key) : List Key :=
  (orderedCatalog.filter
    (fun key => vertexCandidate access cut queryPrefix key && strictlyBeyond direction boundary key)).take limit

theorem scan_page_has_scope_and_strict_resume (access : Access) (cut : Cut) (queryPrefix : String)
    (direction : Direction) (boundary : Option String) (limit : Nat) (catalog : List Key)
    (key : Key) (returned : key ∈ scanPage access cut queryPrefix direction boundary limit catalog) :
    access.allows key = true ∧ cut.liveVertex key = true ∧ queryPrefix.isPrefixOf key.logical = true ∧
      strictlyBeyond direction boundary key = true := by
  have filtered := List.mem_of_mem_take returned
  simpa [vertexCandidate, Bool.and_eq_true, and_assoc] using (List.mem_filter.mp filtered).2

theorem scan_page_never_exceeds_limit (access : Access) (cut : Cut) (queryPrefix : String)
    (direction : Direction) (boundary : Option String) (limit : Nat) (catalog : List Key) :
    (scanPage access cut queryPrefix direction boundary limit catalog).length ≤ limit := by
  simp only [scanPage, List.length_take]
  exact Nat.min_le_left _ _

theorem hidden_vertex_does_not_increase_count (access : Access) (cut : Cut) (queryPrefix : String)
    (catalog : List Key) (key : Key) (denied : access.allows key = false) :
    vertexCount access cut queryPrefix (key :: catalog) = vertexCount access cut queryPrefix catalog := by
  simp [vertexCount, vertexCandidate, denied]

/-- Score production and key-byte comparison are separate from visibility.
Filtering an already ranked list preserves relative order among the surviving
candidates. It is necessary to filter before taking the bounded result. -/
structure Ranked where
  key : Key
  generation : Nat
  revision : Nat
  version : Nat
  score : Int
  deriving DecidableEq, Repr

def rankedPage (access : Access) (cut : Cut) (queryPrefix : String) (limit : Nat)
    (ranks : List Ranked) : List Ranked :=
  (ranks.filter (fun rank => vertexCandidate access cut queryPrefix rank.key)).take limit

theorem hidden_rank_does_not_consume_slot (access : Access) (cut : Cut) (queryPrefix : String)
    (limit : Nat) (rank : Ranked) (ranks : List Ranked) (denied : access.allows rank.key = false) :
    rankedPage access cut queryPrefix limit (rank :: ranks) = rankedPage access cut queryPrefix limit ranks := by
  simp [rankedPage, vertexCandidate, denied]

theorem ranked_page_preserves_relative_order (access : Access) (cut : Cut) (queryPrefix : String)
    (limit : Nat) (ranks : List Ranked) : (rankedPage access cut queryPrefix limit ranks).Sublist ranks :=
  (List.take_sublist _ _).trans List.filter_sublist

def hydrate (cut : Cut) (rank : Ranked) : Option Vertex :=
  if cut.generation = rank.generation ∧ cut.revision = rank.revision then
    (cut.vertexAt rank.key).filter (fun row => decide (row.version = rank.version))
  else none

theorem hydrated_value_matches_selected_revision (cut : Cut) (rank : Ranked) (row : Vertex)
    (result : hydrate cut rank = some row) :
    cut.generation = rank.generation ∧ cut.revision = rank.revision ∧
      cut.vertexAt rank.key = some row ∧ row.version = rank.version := by
  unfold hydrate at result
  split at result
  next sameCut =>
    have saved : cut.vertexAt rank.key = some row ∧ row.version = rank.version := by
      simpa using result
    exact ⟨sameCut.1, sameCut.2, saved⟩
  next => contradiction

theorem different_cut_cannot_hydrate (cut : Cut) (rank : Ranked)
    (mismatch : cut.generation ≠ rank.generation ∨ cut.revision ≠ rank.revision) :
    hydrate cut rank = none := by
  rcases mismatch with mismatch | mismatch <;> simp [hydrate, mismatch]

def foldedPrefixAdmissible (sourceOrder : Bool) (primarySources : Nat) : Bool :=
  sourceOrder || decide (primarySources = 0)

theorem unmarked_fold_requires_no_primary_sources (primarySources : Nat) :
    foldedPrefixAdmissible false primarySources = true ↔ primarySources = 0 := by
  simp [foldedPrefixAdmissible]

/-- Induced traversals and exported edge frames select only live, admitted
edges from the cut. Prefix filtering may admit the seed as a narrow exception
to the user-supplied prefix; it never exempts scope, namespace or liveness. -/
def traversable (access : Access) (cut : Cut) (queryPrefix : String) (seed key : Key) : Bool :=
  access.allows key && cut.liveVertex key &&
    (decide (key = seed) || queryPrefix.isPrefixOf key.logical)

inductive Path (access : Access) (cut : Cut) (queryPrefix : String) (seed : Key) : List Key → Prop where
  | start (admitted : traversable access cut queryPrefix seed seed = true) :
      Path access cut queryPrefix seed [seed]
  | step {origin target : Key} {rest : List Key} {edge : Edge}
      (previous : Path access cut queryPrefix seed (origin :: rest))
      (committed : cut.edgeAt origin target = some edge)
      (targetAdmitted : traversable access cut queryPrefix seed target = true) :
      Path access cut queryPrefix seed (target :: origin :: rest)

theorem path_has_no_hidden_bridge (access : Access) (cut : Cut) (queryPrefix : String)
    (seed : Key) (steps : List Key) (path : Path access cut queryPrefix seed steps) :
    ∀ key ∈ steps, access.allows key = true := by
  induction path with
  | start admitted =>
    intro key member
    simp only [List.mem_singleton] at member
    subst key
    simpa [traversable, Bool.and_eq_true] using
      (Bool.and_eq_true_iff.mp (Bool.and_eq_true_iff.mp admitted).1).1
  | @step origin target rest edge previous committed targetAdmitted before =>
    intro key member
    rcases List.mem_cons.mp member with equal | member
    · subst key
      exact (Bool.and_eq_true_iff.mp (Bool.and_eq_true_iff.mp targetAdmitted).1).1
    · exact before key member

def selectedEdge (access : Access) (cut : Cut) (edge : Edge) : Bool :=
  access.allows edge.tail && access.allows edge.head &&
    decide (cut.edgeAt edge.tail edge.head = some edge)

def visibleEdges (access : Access) (cut : Cut) (catalog : List Edge) : List Edge :=
  catalog.filter (selectedEdge access cut)

theorem selected_edge_discloses_only_live_readable_endpoints
    (access : Access) (cut : Cut) (catalog : List Edge) (edge : Edge)
    (returned : edge ∈ visibleEdges access cut catalog) :
    access.allows edge.tail = true ∧ access.allows edge.head = true ∧
      cut.liveVertex edge.tail = true ∧ cut.liveVertex edge.head = true := by
  have selected := (List.mem_filter.mp returned).2
  have checks : (access.allows edge.tail = true ∧ access.allows edge.head = true) ∧
      cut.edgeAt edge.tail edge.head = some edge := by
    simpa [selectedEdge, Bool.and_eq_true] using selected
  exact ⟨checks.1.1, checks.1.2, edge_point_requires_live_endpoints cut edge.tail edge.head edge checks.2⟩

def edgeBeyond (boundary : Option (String × String)) (edge : Edge) : Bool :=
  match boundary with
  | none => true
  | some (tail, head) => decide (tail < edge.tail.logical) ||
      (decide (tail = edge.tail.logical) && decide (head < edge.head.logical))

def edgeScanPage (access : Access) (cut : Cut) (tailPrefix headPrefix : String)
    (boundary : Option (String × String)) (limit : Nat) (orderedCatalog : List Edge) : List Edge :=
  ((visibleEdges access cut orderedCatalog).filter (fun edge =>
    tailPrefix.isPrefixOf edge.tail.logical && headPrefix.isPrefixOf edge.head.logical &&
      edgeBeyond boundary edge)).take limit

theorem edge_scan_resumes_inside_visible_intersection
    (access : Access) (cut : Cut) (tailPrefix headPrefix : String)
    (boundary : Option (String × String)) (limit : Nat) (orderedCatalog : List Edge) (edge : Edge)
    (returned : edge ∈ edgeScanPage access cut tailPrefix headPrefix boundary limit orderedCatalog) :
    access.allows edge.tail = true ∧ access.allows edge.head = true ∧
      tailPrefix.isPrefixOf edge.tail.logical = true ∧ headPrefix.isPrefixOf edge.head.logical = true ∧
      edgeBeyond boundary edge = true := by
  have filtered := List.mem_filter.mp (List.mem_of_mem_take returned)
  have visible := selected_edge_discloses_only_live_readable_endpoints access cut orderedCatalog edge filtered.1
  have checks : (tailPrefix.isPrefixOf edge.tail.logical = true ∧
      headPrefix.isPrefixOf edge.head.logical = true) ∧ edgeBeyond boundary edge = true := by
    simpa [Bool.and_eq_true] using filtered.2
  exact ⟨visible.1, visible.2.1, checks.1.1, checks.1.2, checks.2⟩

inductive Incidence where
  | outgoing
  | incoming
  | both

def countEdgeIncidence (kind : Incidence) (vertex : Key) (edge : Edge) : Nat :=
  let outgoing := if edge.tail = vertex then 1 else 0
  let incoming := if edge.head = vertex then 1 else 0
  match kind with
  | .outgoing => outgoing
  | .incoming => incoming
  | .both => outgoing + incoming

def degree (access : Access) (cut : Cut) (kind : Incidence) (vertex : Key) (edges : List Edge) : Nat :=
  ((visibleEdges access cut edges).map (countEdgeIncidence kind vertex)).sum

theorem hidden_endpoint_does_not_contribute_to_degree (access : Access) (cut : Cut)
    (kind : Incidence) (vertex : Key) (edge : Edge) (edges : List Edge)
    (hidden : access.allows edge.tail = false ∨ access.allows edge.head = false) :
    degree access cut kind vertex (edge :: edges) = degree access cut kind vertex edges := by
  rcases hidden with hidden | hidden <;> simp [degree, visibleEdges, selectedEdge, hidden]

theorem self_loop_counts_twice_for_both (key : Key) (expires : Option Nat) :
    countEdgeIncidence .both key ⟨key, key, true, expires⟩ = 2 := by
  simp [countEdgeIncidence]

structure CursorBinding where
  endpoint : Nat
  namespaceId : Nat
  principal : Nat
  policyRevision : Nat
  request : String
  deriving DecidableEq, Repr

/-- The transport has authenticated the encoded binding before this model's
comparison. Search additionally holds immutable snapshots in a bounded store. -/
structure SearchSession where
  binding : CursorBinding
  expires : Nat
  retained : List Ranked
  deriving DecidableEq, Repr

def continueSearch (current : CursorBinding) (now offset limit : Nat) (session : SearchSession) :
    Except Failure (List Ranked) :=
  if current ≠ session.binding then .error .invalidCursor
  else if session.expires ≤ now then .error .staleCursor
  else .ok ((session.retained.drop offset).take limit)

theorem cursor_scope_change_discloses_nothing (session : SearchSession) (binding : CursorBinding)
    (changed : binding ≠ session.binding) (now offset limit : Nat) :
    continueSearch binding now offset limit session = .error .invalidCursor := by
  simp [continueSearch, changed]

theorem expired_session_cannot_resume (session : SearchSession)
    (now offset limit : Nat) (expired : session.expires ≤ now) :
    continueSearch session.binding now offset limit session = .error .staleCursor := by
  simp [continueSearch, expired]

theorem search_continuation_uses_retained_order (session : SearchSession)
    (now offset limit : Nat) (live : now < session.expires) :
    continueSearch session.binding now offset limit session =
      .ok ((session.retained.drop offset).take limit) := by
  simp [continueSearch, Nat.not_le.mpr live]

inductive ChangeIdentity where
  | vertex (key : Key)
  | edge (tail head : Key)
  deriving DecidableEq, Repr

def changeAllowed (access : Access) (queryPrefix : String) (change : ChangeIdentity) : Bool :=
  let permitted := fun key => access.allows key && queryPrefix.isPrefixOf key.logical
  match change with
  | .vertex key => permitted key
  | .edge tail head => permitted tail && permitted head

def projectedChanges (access : Access) (queryPrefix : String) (changes : List ChangeIdentity) :
    List ChangeIdentity :=
  changes.filter (changeAllowed access queryPrefix)

theorem change_edge_requires_both_reads_even_after_delete
    (access : Access) (queryPrefix : String) (changes : List ChangeIdentity) (tail head : Key)
    (returned : ChangeIdentity.edge tail head ∈ projectedChanges access queryPrefix changes) :
    access.allows tail = true ∧ access.allows head = true := by
  have allowed := (List.mem_filter.mp returned).2
  have checks : (access.allows tail = true ∧ queryPrefix.isPrefixOf tail.logical = true) ∧
      (access.allows head = true ∧ queryPrefix.isPrefixOf head.logical = true) := by
    simpa [changeAllowed, Bool.and_eq_true] using allowed
  exact ⟨checks.1.1, checks.2.1⟩

structure ChangeFrame where
  identities : List ChangeIdentity
  checkpoint : Option Nat
  deriving DecidableEq, Repr

def changeFrames (checkpoint : Nat) : List (List ChangeIdentity) → List ChangeFrame
  | [] => []
  | [last] => [⟨last, some checkpoint⟩]
  | piece :: next :: rest => ⟨piece, none⟩ :: changeFrames checkpoint (next :: rest)

theorem incomplete_change_frame_has_no_checkpoint (checkpoint : Nat)
    (piece next : List ChangeIdentity) (rest : List (List ChangeIdentity)) :
    (changeFrames checkpoint (piece :: next :: rest)).head?.map ChangeFrame.checkpoint = some none := by
  rfl

theorem complete_change_frames_keep_only_final_checkpoint (checkpoint : Nat)
    (pieces : List (List ChangeIdentity)) (nonempty : pieces ≠ []) :
    (changeFrames checkpoint pieces).filterMap ChangeFrame.checkpoint = [checkpoint] := by
  induction pieces with
  | nil => contradiction
  | cons piece rest before =>
    cases rest with
    | nil => simp [changeFrames]
    | cons next remaining =>
      rw [changeFrames]
      change (changeFrames checkpoint (next :: remaining)).filterMap ChangeFrame.checkpoint = [checkpoint]
      exact before (by simp)

/-- Byte, row and work dimensions have separate owners in the implementation.
This is one coordinate of the bounded-attempt contract. -/
def releasePage (certified : Bool) (charged budget : Nat) (page : List α) :
    Except Failure (List α) :=
  if !certified then .error .unavailable
  else if budget < charged then .error .resourceExhausted
  else .ok page

theorem uncertified_read_cannot_release_page (charged budget : Nat) (page : List α) :
    releasePage false charged budget page = .error .unavailable := by
  simp [releasePage]

theorem exhausted_read_cannot_release_partial_page (charged budget : Nat) (page : List α)
    (exhausted : budget < charged) :
    releasePage true charged budget page = .error .resourceExhausted := by
  simp [releasePage, exhausted]

def releaseSearchPage (graphCertified storageOpened searchCertified : Bool)
    (charged budget : Nat) (page : List α) : Except Failure (List α) :=
  if !graphCertified then .error .unavailable
  else if !(storageOpened && searchCertified) then .error .indexIncomplete
  else releasePage true charged budget page

theorem derived_outage_preserves_certified_graph_reads
    (searchCertified : Bool) (charged budget : Nat) (page : List α) (within : charged ≤ budget) :
    releaseSearchPage true false searchCertified charged budget page = .error .indexIncomplete ∧
      releasePage true charged budget page = .ok page := by
  simp [releaseSearchPage, releasePage, Nat.not_lt_of_ge within]

theorem reopened_search_requires_certification (charged budget : Nat) (page : List α) :
    releaseSearchPage true true false charged budget page = .error .indexIncomplete := by
  simp [releaseSearchPage]

end Lantern.Query
