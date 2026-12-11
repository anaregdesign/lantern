import Std

namespace Lantern.Durability

/-! Observable state and ownership in the durable production profile. -/

abbrev Bytes := List UInt8

structure Origin where
  node : Nat
  seq : Nat
  hlc : Nat
  deriving DecidableEq

structure ReceiptImage where
  epoch : Nat
  policy : Bytes
  clock : Nat
  activeRows : Bytes
  retiredRows : Bytes
  deriving DecidableEq

/-- Evidence fields abstract the certified content and order of each component. -/
structure Cut where
  generation : Nat
  revision : Nat
  graph : Bytes
  receipts : Option ReceiptImage
  origins : List Origin
  relayTip : Nat
  relayBytes : Bytes
  hlc : Nat
  searchJournal : Bytes
  deriving DecidableEq

structure ReceiptIdentity where
  epoch : Nat
  operation : Bytes
  group : Bytes
  position : Nat
  count : Nat
  intent : Bytes
  deriving DecidableEq

structure Original where
  identity : ReceiptIdentity
  result : Bytes
  relay : Bytes
  deriving DecidableEq

inductive ReplayDecision where
  | fresh
  | duplicate (result : Bytes)
  | conflict
  | noLongerProvable
  | continuityMismatch
  | forbidden
  | blindAccepted
  deriving DecidableEq

/-- The stored Original is a certified lookup by operation ID. A request deadline
has already been derived from its encoded issuance and immutable epoch policy. -/
def classifyReceipt
    (request : ReceiptIdentity) (stored : Option (Original × Nat))
    (epoch clock deadline : Nat) (continuity authorized : Bool) : ReplayDecision :=
  if !authorized then .forbidden
  else match stored with
  | some (original, retainedUntil) =>
    if retainedUntil ≤ clock then .noLongerProvable
    else if original.identity = request then .duplicate original.result else .conflict
  | none =>
    if request.epoch ≠ epoch ∨ deadline ≤ clock then .noLongerProvable
    else if continuity then .fresh else .continuityMismatch

theorem authorizedDuplicateReturnsOriginal (original : Original) (epoch clock deadline retainedUntil : Nat)
    (live : clock < retainedUntil) (continuity : Bool) :
    classifyReceipt original.identity (some (original, retainedUntil)) epoch clock deadline continuity true =
      .duplicate original.result := by
  simp [classifyReceipt, Nat.not_le.mpr live]

theorem unseenRetiredReceiptCannotExecute (request : ReceiptIdentity) (epoch clock deadline : Nat)
    (retired : request.epoch ≠ epoch) (continuity : Bool) :
    classifyReceipt request none epoch clock deadline continuity true = .noLongerProvable := by
  simp [classifyReceipt, retired]

theorem unseenExpiredReceiptCannotExecute (request : ReceiptIdentity) (epoch clock deadline : Nat)
    (expired : deadline ≤ clock) (continuity : Bool) :
    classifyReceipt request none epoch clock deadline continuity true = .noLongerProvable := by
  simp [classifyReceipt, expired]

theorem reclaim_expired_retired_receipt_preserves_decision (original : Original)
    (activeEpoch clock deadline : Nat) (retired : original.identity.epoch ≠ activeEpoch)
    (expired : deadline ≤ clock) (continuity authorized : Bool) :
    classifyReceipt original.identity (some (original, deadline)) activeEpoch clock deadline continuity authorized =
      classifyReceipt original.identity none activeEpoch clock deadline continuity authorized := by
  cases authorized <;> simp [classifyReceipt, retired, expired]

theorem mutationAuthorityPrecedesReplay (request : ReceiptIdentity)
    (stored : Option (Original × Nat)) (epoch clock deadline : Nat) (continuity : Bool) :
    classifyReceipt request stored epoch clock deadline continuity false = .forbidden := by
  simp [classifyReceipt]

/-- Authority to perform a write and authority to see its result are independent.
This projection covers private receipt decisions after preflight. It does not
mask input, authority, transport or durability failures. -/
def projectReceipt (detailed : Bool) (decision : ReplayDecision) : ReplayDecision :=
  if detailed then decision else
    match decision with
    | .duplicate _ | .conflict | .noLongerProvable | .continuityMismatch => .blindAccepted
    | other => other

theorem blindReplayDoesNotDiscloseResultOrConflict (result : Bytes) :
    projectReceipt false (.duplicate result) = .blindAccepted ∧
    projectReceipt false .conflict = .blindAccepted ∧
    projectReceipt false .noLongerProvable = .blindAccepted := by
  exact ⟨rfl, rfl, rfl⟩

inductive StatusView where
  | forbidden
  | absent
  | original (result : Bytes)
  | blindAccepted
  deriving DecidableEq

/-- Detailed, retained receipt evidence was independently certified. Whole
domain read is required to conclude absence with no resource evidence. -/
def receiptStatus (readAuthority wholeDomain detail : Bool) (record : Option Bytes) : StatusView :=
  if !readAuthority then .forbidden else
    match record with
    | none => if wholeDomain then .absent else .forbidden
    | some result => if detail then .original result else .blindAccepted

theorem missingReceiptDoesNotDiscloseAbsenceToScopedReader (detail : Bool) :
    receiptStatus true false detail none = .forbidden := by
  rfl

def protectedReceiptStatus (readAuthority wholeDomain detail provenanceVerified : Bool)
    (record : Option Bytes) : StatusView :=
  if record.isSome && !provenanceVerified then .forbidden
  else receiptStatus readAuthority wholeDomain detail record

theorem unprovenReceiptCannotUseWholeDomainGrant (result : Bytes) (detail : Bool) :
    protectedReceiptStatus true true detail false (some result) = .forbidden := by
  rfl

def receiptBaselineClock (observed incoming : Nat) (pristine : Bool) : Option Nat :=
  if observed ≤ incoming then some incoming else if pristine then some observed else none

theorem lowerReceiptBaselineClockRequiresPristine (observed incoming : Nat)
    (older : incoming < observed) :
    receiptBaselineClock observed incoming false = none ∧
      receiptBaselineClock observed incoming true = some observed := by
  simp [receiptBaselineClock, Nat.not_le.mpr older]

inductive Pool where
  | workspace
  | cache
  | scratch
  | descriptor
  | generationPin
  | stream
  | waiter
  | accepted
  deriving DecidableEq

abbrev Charge := Pool → Nat

def used (charges : List Charge) (pool : Pool) : Nat :=
  (charges.map fun charge => charge pool).sum

def Fits (limit : Charge) (charges : List Charge) : Prop :=
  ∀ pool, used charges pool ≤ limit pool

/-- Owners include live work, retired work, and borrowed objects through release.
Admission is pointwise so an unused slot cannot compensate for excess bytes. -/
inductive AccountStep (limit : Charge) : List Charge → List Charge → Prop where
  | acquire (fits : Fits limit (charge :: owners)) :
      AccountStep limit owners (charge :: owners)
  | release : AccountStep limit (charge :: owners) owners
  | refuse : AccountStep limit owners owners

theorem accountStepPreservesLimit {limit : Charge} {before after : List Charge}
    (fits : Fits limit before) (step : AccountStep limit before after) : Fits limit after := by
  cases step with
  | acquire allowed => exact allowed
  | @release charge owners =>
    intro pool
    have charged := fits pool
    simp only [used, List.map_cons, List.sum_cons] at charged ⊢
    omega
  | refuse => exact fits

def borrowedFits (limit old replacement : Nat) : Prop := old + replacement ≤ limit

theorem replacementChargesBothWhileBorrowed (limit old replacement : Nat)
    (fits : borrowedFits limit old replacement) : old ≤ limit ∧ replacement ≤ limit := by
  unfold borrowedFits at fits
  omega

def admitFreshVolume (limit owned request : Nat) : Option Nat :=
  if owned + request ≤ limit then some (owned + request) else none

theorem acceptedRecoveryChargeReducesFreshVolume (limit owned recovery request : Nat)
    (excess : limit < owned + recovery + request) :
    admitFreshVolume limit (owned + recovery) request = none := by
  simp [admitFreshVolume, Nat.not_le.mpr excess]

/-- The input is an abstract sequence of durable page widths. It represents the
backing store and is not part of the resident workspace. Each page is released
before loading the next. The result records the peak, not the sum. -/
def visitPages (limit : Nat) : List Nat → Option Nat
  | [] => some 0
  | width :: remaining =>
    if width ≤ limit then (visitPages limit remaining).map (max width) else none

theorem retainedHistoryDoesNotEnlargeAdmittedPage (limit : Nat) (pages : List Nat) (peak : Nat)
    (scan : visitPages limit pages = some peak) : peak ≤ limit := by
  induction pages generalizing peak with
  | nil =>
    simp [visitPages] at scan
    omega
  | cons width remaining ih =>
    simp only [visitPages] at scan
    split at scan
    next admitted =>
      cases tail : visitPages limit remaining with
      | none => simp [tail] at scan
      | some restPeak =>
        simp [tail] at scan
        subst peak
        have bounded := ih restPeak tail
        omega
    next => simp at scan

/-- Mutations and verified Snapshot replacement share the one selector. The
proposal represents the whole cut. Storage verification is external to Lean. -/
structure Proposal where
  before : Cut
  after : Cut
  original : Option Original
  requiredRecovery : Nat
  retainedRecovery : Nat
  deriving DecidableEq

def Proposal.admitted (p : Proposal) : Prop :=
  p.requiredRecovery ≤ p.retainedRecovery ∧ p.before.revision < p.after.revision

/-- A successful ordinary write uses an admitted native batch or staged input
on the selected generation. Generation transfer has its own proof. -/
def selectActiveRows (prior candidate : Cut) (batchFits stagedFits : Bool) : Cut :=
  if (batchFits || stagedFits) = true ∧ prior.generation = candidate.generation ∧
      candidate.revision = prior.revision + 1 then candidate else prior

theorem active_write_limit_preserves_predecessor (prior candidate : Cut) :
    selectActiveRows prior candidate false false = prior := by
  simp [selectActiveRows]

theorem active_write_never_changes_generation (prior candidate : Cut) (batchFits stagedFits : Bool) :
    (selectActiveRows prior candidate batchFits stagedFits).generation = prior.generation := by
  unfold selectActiveRows
  split
  next admitted => exact admitted.2.1.symm
  next => rfl

inductive Phase where
  | serving (cut : Cut)
  | staged (p : Proposal)
  | attempting (p : Proposal)
  | fenced (physical : Cut) (held : Option Proposal)
  | opening (physical : Cut) (held : Option Proposal)
  deriving DecidableEq

def Phase.selected : Phase → Cut
  | .serving cut | .fenced cut _ | .opening cut _ => cut
  | .staged p | .attempting p => p.before

def Phase.public : Phase → Option Cut
  | .serving cut => some cut
  | .staged p => some p.before
  | _ => none

def Phase.owner : Phase → Option Proposal
  | .staged p | .attempting p => some p
  | .fenced _ held | .opening _ held => held
  | .serving _ => none

/-- Certification independently verifies the physical selector and that
replay, Search and configured authority permit opening that same cut. -/
structure Verification where
  observed : Cut
  storage : Bool
  replay : Bool
  search : Bool
  authority : Bool
  deriving DecidableEq

def Verification.certifies (v : Verification) (cut : Cut) : Prop :=
  v.observed = cut ∧ v.storage = true ∧ v.replay = true ∧ v.search = true ∧ v.authority = true

inductive Step : Phase → Phase → Prop where
  | stage (admitted : Proposal.admitted p) : Step (.serving p.before) (.staged p)
  | cancelStaged : Step (.staged p) (.serving p.before)
  | attempt : Step (.staged p) (.attempting p)
  | cancelAttempt : Step (.attempting p) (.attempting p)
  | definiteAbort : Step (.attempting p) (.serving p.before)
  | commitAndPublish : Step (.attempting p) (.serving p.after)
  | lostBeforeCommit : Step (.attempting p) (.fenced p.before (some p))
  | lostAfterCommit : Step (.attempting p) (.fenced p.after (some p))
  | provedCommitInterrupted : Step (.attempting p) (.fenced p.after (some p))
  | reopenFenced : Step (.fenced cut held) (.opening cut held)
  | reopenServing : Step (.serving cut) (.opening cut none)
  | certifyReopen (verification : Verification) (checked : verification.certifies cut) :
      Step (.opening cut held) (.serving cut)

/-- The resource ledger protects the original through every modeled phase,
including recovery after a selection has become ambiguous. -/
def Phase.accounted (phase : Phase) : Prop :=
  ∀ p, phase.owner = some p → p.admitted

theorem accountingSurvivesStep {current next : Phase} (charged : current.accounted)
    (step : Step current next) : next.accounted := by
  cases step <;> simp_all [Phase.accounted, Phase.owner]

inductive Trace : Phase → Phase → Prop where
  | done (phase : Phase) : Trace phase phase
  | next (history : Trace origin middle) (step : Step middle destination) :
      Trace origin destination

theorem recoveryAllowanceSurvivesExecution (initial : Cut) {current : Phase}
    (trace : Trace (.serving initial) current) : current.accounted := by
  have extend : ∀ {start endPhase}, Trace start endPhase → start.accounted → endPhase.accounted := by
    intro start endPhase history
    induction history with
    | done =>
      exact id
    | next _ step preserved =>
      exact fun pre => accountingSurvivesStep (preserved pre) step
  exact extend trace (by simp [Phase.accounted, Phase.owner])

theorem publicUsesExactlySelectedCut (phase : Phase) (cut : Cut) (h : phase.public = some cut) :
    phase.selected = cut := by
  cases phase <;> simp_all [Phase.public, Phase.selected]

theorem definiteAbortLeavesPublishedCutUnchanged (p : Proposal) :
    Phase.selected (.serving p.before) = Phase.selected (.attempting p) ∧
    Phase.public (.serving p.before) = Phase.public (.staged p) := by
  exact ⟨rfl, rfl⟩

theorem bothAmbiguousOutcomesFenceReaders (p : Proposal) :
    Phase.public (.fenced p.before (some p)) = none ∧
    Phase.public (.fenced p.after (some p)) = none := by
  exact ⟨rfl, rfl⟩

theorem fencedReopenRetainsOwnerAndSelectedCut {cut : Cut} {held : Option Proposal} {next : Phase}
    (step : Step (.fenced cut held) next) :
    next.public = none ∧ next.selected = cut ∧ next.owner = held := by
  cases step
  exact ⟨rfl, rfl, rfl⟩

theorem postCommitRecoveryPreservesOriginal (p : Proposal) :
    Phase.selected (.opening p.after (some p)) = p.after ∧
    (Phase.owner (.opening p.after (some p))).bind Proposal.original = p.original := by
  exact ⟨rfl, rfl⟩

theorem openingCannotOfferUnverifiedCut {selected returned : Cut} {held : Option Proposal}
    {next : Phase} (step : Step (.opening selected held) next)
    (ready : next.public = some returned) :
    returned = selected ∧ ∃ witness : Verification, witness.certifies returned := by
  cases step with
  | certifyReopen verification checked =>
    have same : selected = returned := Option.some.inj ready
    subst returned
    exact ⟨rfl, verification, checked⟩

/-- Called after signature, scope, canonical bytes and clock checks. A gap can
be queued with independent admission, but cannot advance durable progress. -/
def advanceOrigin (frontier seq : Nat) (committed : Bool) : Nat :=
  if seq = frontier + 1 ∧ committed = true then seq else frontier

theorem originCannotSkipGap (frontier seq : Nat) (gap : frontier + 1 < seq) (committed : Bool) :
    advanceOrigin frontier seq committed = frontier := by
  have notNext : seq ≠ frontier + 1 := by omega
  simp [advanceOrigin, notNext]

theorem onlyCommittedContiguousOriginAdvances (frontier seq : Nat) (committed : Bool)
    (advanced : frontier < advanceOrigin frontier seq committed) :
    seq = frontier + 1 ∧ committed = true := by
  unfold advanceOrigin at advanced
  split at advanced
  next h => exact h
  next => omega

inductive SnapshotProfile where
  | graphOnly
  | receipt
  deriving DecidableEq

inductive SnapshotFormat where
  | unspecified
  | graphOnlyV1
  | receipt
  | unknown (tag : Nat)
  deriving DecidableEq

def SnapshotProfile.requiredFormat : SnapshotProfile → SnapshotFormat
  | .graphOnly => .graphOnlyV1
  | .receipt => .receipt

def acceptsSnapshot (profile : SnapshotProfile) (advertised requested header : SnapshotFormat) : Bool :=
  advertised == profile.requiredFormat && requested == profile.requiredFormat &&
    header == profile.requiredFormat

theorem missingSnapshotFormatCannotSelect (profile : SnapshotProfile) (a b : SnapshotFormat) :
    acceptsSnapshot profile .unspecified a b = false ∧
    acceptsSnapshot profile a .unspecified b = false ∧
    acceptsSnapshot profile a b .unspecified = false := by
  cases profile <;> simp [acceptsSnapshot, SnapshotProfile.requiredFormat]

theorem receiptSnapshotRejectsGraphOnlyHeader (advertised requested : SnapshotFormat) :
    acceptsSnapshot .receipt advertised requested .graphOnlyV1 = false := by
  simp [acceptsSnapshot, SnapshotProfile.requiredFormat]

structure ResumeState where
  responder : Nat
  scope : Nat
  nextSeq : Nat
  deriving DecidableEq

def acceptsTail (s : ResumeState) (responder scope seq : Nat) : Prop :=
  s.responder = responder ∧ s.scope = scope ∧ s.nextSeq = seq

def deliverTail (s : ResumeState) (responder scope seq : Nat) : Option ResumeState :=
  if s.responder = responder ∧ s.scope = scope ∧ s.nextSeq = seq then
    some { s with nextSeq := seq + 1 }
  else none

theorem tailCannotChangeResponder (s : ResumeState) (responder scope seq : Nat)
    (accepted : acceptsTail s responder scope seq) : responder = s.responder := by
  exact accepted.1.symm

theorem tailAdvancesOnlyOnePosition (s next : ResumeState) (responder scope seq : Nat)
    (delivered : deliverTail s responder scope seq = some next) :
    acceptsTail s responder scope seq ∧
    next.responder = s.responder ∧ next.scope = s.scope ∧ next.nextSeq = s.nextSeq + 1 := by
  unfold deliverTail at delivered
  split at delivered
  next allowed =>
    simp at delivered
    subst next
    exact ⟨allowed, rfl, rfl, by rw [allowed.2.2]⟩
  next => simp at delivered

/-- Reclaim requires an inactive generation with no remaining borrowers or
owners. Eligible sweeps still use admitted batch work. -/
def mayReclaim (generation selected pins ownership : Nat) : Prop :=
  generation ≠ selected ∧ pins = 0 ∧ ownership = 0

theorem pinnedGenerationCannotBeReclaimed (generation selected pins ownership : Nat)
    (pinned : 0 < pins) : ¬ mayReclaim generation selected pins ownership := by
  intro reclaim
  have zero := reclaim.2.1
  omega

structure RetirementState where
  selected : Nat
  pins : Nat
  pending : Nat
  storageHealthy : Bool

def fenceFailedReclaim (state : RetirementState) : RetirementState :=
  { state with storageHealthy := false }

theorem reclaimCapacityFailureFencesAndKeepsOwnership (before : RetirementState) :
    (fenceFailedReclaim before).selected = before.selected ∧
    (fenceFailedReclaim before).pins = before.pins ∧
    (fenceFailedReclaim before).pending = before.pending ∧
    (fenceFailedReclaim before).storageHealthy = false := by
  exact ⟨rfl, rfl, rfl, rfl⟩

structure LocalAuthorEvidence where
  sequence : Nat
  hlc : Nat
  originalDigest : Nat
  deriving DecidableEq

structure NativeRelayWitness where
  tip : Nat
  firstRetained : Nat
  localAuthor : Option LocalAuthorEvidence

/-- A remote publication can advance and truncate the Relay. The separately
selected last local Original survives that change. -/
def appendRemoteRelay (previous : NativeRelayWitness) (retainFrom : Nat) : NativeRelayWitness :=
  { previous with tip := previous.tip + 1, firstRetained := max previous.firstRetained retainFrom }

theorem advancing_and_pruning_relay_preserves_local_original (previous : NativeRelayWitness)
    (retainFrom : Nat) :
    (appendRemoteRelay previous retainFrom).tip = previous.tip + 1 ∧
    retainFrom ≤ (appendRemoteRelay previous retainFrom).firstRetained ∧
    (appendRemoteRelay previous retainFrom).localAuthor = previous.localAuthor := by
  exact ⟨rfl, Nat.le_max_right _ _, rfl⟩

def couldReopenWitnessedAuthor (acknowledged : LocalAuthorEvidence) (restored : NativeRelayWitness) : Prop :=
  restored.localAuthor = some acknowledged

theorem unknown_local_original_cannot_resume_author (acknowledged : LocalAuthorEvidence)
    (restored : NativeRelayWitness) (missing : restored.localAuthor = none) :
    ¬ couldReopenWitnessedAuthor acknowledged restored := by
  simp [couldReopenWitnessedAuthor, missing]

structure Backup where
  image : Cut
  nativeVerified : Bool
  independentFinalCut : Option Cut
  deriving DecidableEq

def Backup.preservesReceiptEpoch (b : Backup) : Prop :=
  b.nativeVerified = true ∧ b.independentFinalCut = some b.image

theorem receiptEpochRequiresIndependentlyWitnessedCut (b : Backup)
    (unwitnessed : b.independentFinalCut ≠ some b.image) : ¬ b.preservesReceiptEpoch := by
  intro eligible
  exact unwitnessed eligible.2

/-- The point exists only for a verified image. A capacity refusal occurs
before copy and retention changes. The cap models logical charges only. -/
def produceBackup (old : List Backup) (candidate : Backup) (required limit retain : Nat) :
    List Backup :=
  if required ≤ limit ∧ candidate.nativeVerified = true then
    if retain = 0 then candidate :: old else (candidate :: old).take retain
  else old

theorem underfitBackupLeavesRetentionUnchanged (old : List Backup) (candidate : Backup)
    (required limit retain : Nat) (underfit : limit < required) :
    produceBackup old candidate required limit retain = old := by
  simp [produceBackup, Nat.not_le.mpr underfit]

/-- The restore image is detached while the destination's volume owns its charge.
The immutable source remains available independently of this staging state. -/
structure RestoreImage where
  source : Cut
  charge : Nat
  verified : Bool

def admitRestoreImage (source : Cut) (limit owned required : Nat) : Option RestoreImage :=
  (admitFreshVolume limit owned required).map fun _ => ⟨source, required, false⟩

theorem underfitRestoreDoesNotStage (source : Cut) (limit owned required : Nat)
    (underfit : limit < owned + required) :
    admitRestoreImage source limit owned required = none := by
  simp [admitRestoreImage, admitFreshVolume, Nat.not_le.mpr underfit]

def verifyRestoreImage (stage : RestoreImage) (verifiedCut : Option Cut) : RestoreImage :=
  { stage with verified := decide (verifiedCut = some stage.source) }

def selectRestoredCut (stage : RestoreImage) (renameCertified : Bool) : Option Cut :=
  if stage.verified && renameCertified then some stage.source else none

theorem restoreSelectionRequiresExactVerifiedCut (stage : RestoreImage)
    (verifiedCut : Option Cut) (renameCertified : Bool) (selected : Cut)
    (published : selectRestoredCut (verifyRestoreImage stage verifiedCut) renameCertified =
      some selected) : verifiedCut = some selected ∧ renameCertified = true := by
  by_cases exactCut : verifiedCut = some stage.source <;> cases renameCertified <;>
    simp [selectRestoredCut, verifyRestoreImage, exactCut] at published ⊢
  simp [published]

def settleRestoreImage (stage : RestoreImage) (cleaned : Bool) : Option RestoreImage :=
  if cleaned then none else some stage

theorem uncertainRestoreCleanupKeepsCharge (stage : RestoreImage) :
    (settleRestoreImage stage false).map RestoreImage.charge = some stage.charge := by
  rfl

/-- Ordered postings bind the whole group to one count. Exact forward checks
require every primary to own the posting for its epoch, group and position. -/
theorem retired_receipt_position_is_unique
    (groupCount : Nat → Nat → Option Nat)
    (rowAt : Nat → Nat → Nat → Nat → Option Nat)
    (epoch group position leftCount rightCount leftID rightID : Nat)
    (leftGroup : groupCount epoch group = some leftCount)
    (rightGroup : groupCount epoch group = some rightCount)
    (leftPosting : rowAt epoch group position leftCount = some leftID)
    (rightPosting : rowAt epoch group position rightCount = some rightID) :
    leftID = rightID := by
  have sameCount : leftCount = rightCount := Option.some.inj (leftGroup.symm.trans rightGroup)
  subst rightCount
  exact Option.some.inj (leftPosting.symm.trans rightPosting)

end Lantern.Durability
