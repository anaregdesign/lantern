import Std

namespace Lantern.HA.Membership

/-- Times use seconds. The native clock supplies the whole trusted interval
and elapsed evidence. The model does not authenticate clock samples. -/
structure TimeInterval where
  low : Nat
  high : Nat
  deriving DecidableEq

structure Lease where
  starts : Nat
  expires : Nat
  deriving DecidableEq

def clockMargin : Nat := 2
def maximumMembershipLifetime : Nat := 600
def maximumRPCLifetime : Nat := 30

def Lease.covers (lease : Lease) (time : TimeInterval) (margin : Nat) : Prop :=
  time.low ≤ time.high ∧ lease.starts ≤ time.low ∧ time.high + margin < lease.expires

theorem wholeIntervalMustFit (lease : Lease) (time : TimeInterval) (margin : Nat)
    (covers : lease.covers time margin) {point : Nat}
    (inside : time.low ≤ point ∧ point ≤ time.high) :
    lease.starts ≤ point ∧ point + margin < lease.expires :=
  ⟨Nat.le_trans covers.2.1 inside.1,
    Nat.lt_of_le_of_lt (Nat.add_le_add_right inside.2 margin) covers.2.2⟩

/-- The credential and profile fields represent exact identities already
checked by the corresponding wire and cryptographic adapters. -/
structure Domain where
  deployment : Nat
  namespaceFormat : Nat
  authProfile : Nat
  securityGeneration : Nat
  currentAuthorityProfile : Nat
  trustRoots : Nat
  deriving DecidableEq

/-- A stable workload node is separate from the Graph's ephemeral Origin. -/
structure Workload where
  node : Nat
  uri : Nat
  spki : Nat
  privateOrigin : Nat
  deriving DecidableEq

structure SignedRoster where
  domain : Domain
  revision : Nat
  lease : Lease
  member : Nat → Option Workload

def SignedRoster.liveAt (roster : SignedRoster) (time : TimeInterval) : Prop :=
  roster.revision ≠ 0 ∧ roster.lease.starts < roster.lease.expires ∧
  roster.lease.expires - roster.lease.starts ≤ maximumMembershipLifetime ∧
  roster.lease.covers time clockMargin

structure Incarnation where
  workload : Workload
  firstRevision : Nat
  deriving DecidableEq

/-- `owner` identifies one running membership store. A restart cannot borrow
an admission from its predecessor even if its signed roster is identical. -/
structure SelectedRoster where
  owner : Nat
  domain : Domain
  localWorkload : Workload
  roster : SignedRoster
  applied : Nat → Option Incarnation

def mayReplaceRoster (current : SelectedRoster) (next : SignedRoster) (time : TimeInterval)
    (signatureVerified durablyRetained : Bool) : Prop :=
  next.domain = current.domain ∧ current.roster.revision < next.revision ∧
  next.liveAt time ∧ signatureVerified = true ∧ durablyRetained = true

private def nextIncarnation (prior : Option Incarnation) (next : Option Workload)
    (revision : Nat) : Option Incarnation :=
  match next with
  | none => none
  | some workload =>
    match prior with
    | some member =>
      if member.workload = workload then some member else some ⟨workload, revision⟩
    | none => some ⟨workload, revision⟩

private def selectedReplacement (current : SelectedRoster) (next : SignedRoster) : SelectedRoster :=
  { current with
    roster := next
    applied := fun node =>
      let prior := if current.roster.member current.localWorkload.node = some current.localWorkload ∧
          next.member current.localWorkload.node = some current.localWorkload then current.applied node else none
      nextIncarnation prior (next.member node) next.revision }

/-- A rejected update, including any nonidentical same-revision update, grants
no new authority. An exact replay also leaves the current selection intact. -/
noncomputable def selectRoster (current : SelectedRoster) (next : SignedRoster) (time : TimeInterval)
    (signatureVerified durablyRetained : Bool) : SelectedRoster := by
  classical
  exact if mayReplaceRoster current next time signatureVerified durablyRetained then
    selectedReplacement current next else current

private theorem selectRoster_of_accepted (current : SelectedRoster) (next : SignedRoster)
    (time : TimeInterval) (verified retained : Bool)
    (accepted : mayReplaceRoster current next time verified retained) :
    selectRoster current next time verified retained = selectedReplacement current next := by
  simp [selectRoster, accepted]

theorem olderOrConflictingRosterCannotReplace (current : SelectedRoster) (next : SignedRoster)
    (time : TimeInterval) (signatureVerified durablyRetained : Bool)
    (notNewer : next.revision ≤ current.roster.revision) :
    selectRoster current next time signatureVerified durablyRetained = current := by
  have refused : ¬ mayReplaceRoster current next time signatureVerified durablyRetained :=
    fun accepted => Nat.not_lt_of_ge notNewer accepted.2.1
  simp [selectRoster, refused]

theorem renewalPreservesUnchangedIncarnation (current : SelectedRoster) (next : SignedRoster)
    (time : TimeInterval) (verified retained : Bool) (prior : Incarnation)
    (advance : mayReplaceRoster current next time verified retained)
    (localBefore : current.roster.member current.localWorkload.node = some current.localWorkload)
    (localAfter : next.member current.localWorkload.node = some current.localWorkload)
    (old : current.applied prior.workload.node = some prior)
    (unchanged : next.member prior.workload.node = some prior.workload) :
    (selectRoster current next time verified retained).applied prior.workload.node = some prior := by
  simp [selectRoster, advance, selectedReplacement, localBefore, localAfter, old, unchanged,
    nextIncarnation]

structure PeerObservation where
  domain : Domain
  peer : Workload
  certificateWindow : Lease
  tlsVerified : Bool

structure Admission where
  owner : Nat
  domain : Domain
  member : Incarnation
  originalWindow : Lease
  originalLifetime : Nat
  deriving DecidableEq

private def admissionExpiry (current : SelectedRoster) (proof : PeerObservation)
    (time : TimeInterval) : Nat :=
  min (current.roster.lease.expires - clockMargin)
    (min (proof.certificateWindow.expires - clockMargin) (time.high + maximumRPCLifetime))

private def admissionFor (current : SelectedRoster) (proof : PeerObservation)
    (time : TimeInterval) (member : Incarnation) : Admission :=
  ⟨current.owner, current.domain, member, ⟨proof.certificateWindow.starts,
    admissionExpiry current proof time⟩, admissionExpiry current proof time - time.high⟩

noncomputable def admitPeer (current : SelectedRoster) (proof : PeerObservation)
    (time : TimeInterval) : Option Admission := by
  classical
  exact match current.applied proof.peer.node with
  | none => none
  | some member =>
    if proof.tlsVerified = true ∧ proof.domain = current.domain ∧
        current.roster.domain = current.domain ∧ member.workload = proof.peer ∧
        current.roster.member proof.peer.node = some proof.peer ∧
        current.roster.member current.localWorkload.node = some current.localWorkload ∧ current.roster.liveAt time ∧
        proof.certificateWindow.covers time clockMargin then
      some (admissionFor current proof time member) else none

theorem peerAdmissionBindsExactWorkload (current : SelectedRoster) (proof : PeerObservation)
    (time : TimeInterval) (admission : Admission) (accepted : admitPeer current proof time = some admission) :
    admission.owner = current.owner ∧ admission.domain = proof.domain ∧
    admission.member.workload = proof.peer ∧
    current.roster.member proof.peer.node = some proof.peer ∧ proof.tlsVerified = true := by
  unfold admitPeer at accepted
  split at accepted
  next => simp at accepted
  next member prior =>
    split at accepted
    next h =>
      simp only [Option.some.injEq] at accepted
      subst admission
      exact ⟨rfl, h.2.1.symm, h.2.2.2.1, h.2.2.2.2.1, h.1⟩
    next => simp at accepted

theorem capturedAdmissionHasFiniteLifetime (current : SelectedRoster) (proof : PeerObservation)
    (time : TimeInterval) (admission : Admission) (accepted : admitPeer current proof time = some admission) :
    admission.originalWindow.expires ≤ current.roster.lease.expires - clockMargin ∧
    admission.originalWindow.expires ≤ proof.certificateWindow.expires - clockMargin ∧
    admission.originalLifetime ≤ maximumRPCLifetime := by
  unfold admitPeer at accepted
  split at accepted
  next => simp at accepted
  next member prior =>
    split at accepted
    next =>
      simp only [Option.some.injEq] at accepted
      subst admission
      let deadline := admissionExpiry current proof time
      have rosterBound : deadline ≤ current.roster.lease.expires - clockMargin := Nat.min_le_left ..
      have certBound : deadline ≤ proof.certificateWindow.expires - clockMargin :=
        Nat.le_trans (Nat.min_le_right ..) (Nat.min_le_left ..)
      have rpcBound : deadline ≤ time.high + maximumRPCLifetime :=
        Nat.le_trans (Nat.min_le_right ..) (Nat.min_le_right ..)
      exact ⟨rosterBound, certBound, by
        change deadline - time.high ≤ maximumRPCLifetime
        omega⟩
    next => simp at accepted

/-- `elapsed` is verified native elapsed time since capture. The original
request capability is intersected with current membership and certificate time. -/
def Admission.canContinue (admission : Admission) (current : SelectedRoster)
    (time : TimeInterval) (elapsed : Nat) : Prop :=
  admission.owner = current.owner ∧ admission.domain = current.domain ∧
  current.roster.domain = current.domain ∧
  current.roster.member current.localWorkload.node = some current.localWorkload ∧
  current.roster.member admission.member.workload.node = some admission.member.workload ∧
  current.applied admission.member.workload.node = some admission.member ∧ current.roster.liveAt time ∧
  admission.originalWindow.covers time 0 ∧ elapsed < admission.originalLifetime

theorem renewalCannotExtendOriginalAdmission (admission : Admission) (current : SelectedRoster)
    (time : TimeInterval) (elapsed : Nat) (continued : admission.canContinue current time elapsed) :
    time.high < admission.originalWindow.expires ∧ elapsed < admission.originalLifetime := by
  rcases continued with ⟨_, _, _, _, _, _, _, bounds, native⟩
  simpa [Lease.covers] using And.intro bounds.2.2 native

/-- The approved digest and designated workload come from application authority.
Selection uses the one response whose complete bytes matched that digest. -/
def canSelectAuthoredArtifact (original presented : Admission) (donor : Workload)
    (approvedDigest : Nat) (completeDigest : Option Nat) (current : SelectedRoster)
    (time : TimeInterval) (elapsed : Nat) : Prop :=
  presented = original ∧ original.member.workload = donor ∧
    completeDigest = some approvedDigest ∧ original.canContinue current time elapsed

theorem authored_artifact_rejects_replacements_and_incomplete_bytes
    (original presented : Admission) (donor : Workload) (digest : Nat) (complete : Option Nat)
    (current : SelectedRoster) (time : TimeInterval) (elapsed : Nat)
    (wrong : presented ≠ original ∨ original.member.workload ≠ donor ∨ complete ≠ some digest) :
    ¬ canSelectAuthoredArtifact original presented donor digest complete current time elapsed := by
  rintro ⟨same, designated, sameBytes, _⟩
  rcases wrong with replacement | wrongDonor | wrongBytes
  · exact replacement same
  · exact wrongDonor designated
  · exact wrongBytes sameBytes

theorem authored_artifact_selection_retains_original_deadline
    (original presented : Admission) (donor : Workload) (digest : Nat) (complete : Option Nat)
    (current : SelectedRoster) (time : TimeInterval) (elapsed : Nat)
    (allowed : canSelectAuthoredArtifact original presented donor digest complete current time elapsed) :
    time.high < original.originalWindow.expires ∧ elapsed < original.originalLifetime :=
  renewalCannotExtendOriginalAdmission original current time elapsed allowed.2.2.2

theorem localRevocationBreaksRemoteAdmission (admission : Admission) (current : SelectedRoster)
    (time : TimeInterval) (elapsed : Nat)
    (absent : current.roster.member current.localWorkload.node ≠ some current.localWorkload) :
    ¬ admission.canContinue current time elapsed :=
  fun continued => absent continued.2.2.2.1

theorem continuationRequiresExactIncarnation (admission : Admission) (current : SelectedRoster)
    (time : TimeInterval) (elapsed : Nat) (continued : admission.canContinue current time elapsed) :
    admission.owner = current.owner ∧
    current.applied admission.member.workload.node = some admission.member :=
  ⟨continued.1, continued.2.2.2.2.2.1⟩

theorem returningLocalMemberCannotReuseRemoteAdmission (admission : Admission) (current : SelectedRoster)
    (restored : SignedRoster) (restoredAt checkAt : TimeInterval) (elapsed : Nat)
    (oldIncarnation : admission.member.firstRevision ≤ current.roster.revision)
    (localAbsent : current.roster.member current.localWorkload.node ≠ some current.localWorkload)
    (rejoin : mayReplaceRoster current restored restoredAt true true)
    (remoteUnchanged : restored.member admission.member.workload.node = some admission.member.workload) :
    ¬ admission.canContinue (selectRoster current restored restoredAt true true) checkAt elapsed := by
  intro continued
  have selected := selectRoster_of_accepted current restored restoredAt true true rejoin
  have currentIncarnation := (continuationRequiresExactIncarnation admission _ checkAt elapsed continued).2
  rw [selected] at currentIncarnation
  have fresh : some (⟨admission.member.workload, restored.revision⟩ : Incarnation) = some admission.member := by
    simpa [selectedReplacement, localAbsent, remoteUnchanged, nextIncarnation] using currentIncarnation
  have sameRevision := congrArg Incarnation.firstRevision (Option.some.inj fresh)
  change restored.revision = admission.member.firstRevision at sameRevision
  have advance := rejoin.2.1
  omega

theorem rejoinedWorkloadCannotReuseAdmission (admission : Admission) (current : SelectedRoster)
    (removed restored : SignedRoster) (removedAt restoredAt checkAt : TimeInterval) (elapsed : Nat)
    (priorIncarnation : admission.member.firstRevision ≤ current.roster.revision)
    (revoke : mayReplaceRoster current removed removedAt true true)
    (absent : removed.member admission.member.workload.node = none)
    (rejoin : mayReplaceRoster (selectRoster current removed removedAt true true) restored restoredAt true true)
    (sameCredentials : restored.member admission.member.workload.node = some admission.member.workload) :
    ¬ admission.canContinue
      (selectRoster (selectRoster current removed removedAt true true) restored restoredAt true true)
      checkAt elapsed := by
  intro continued
  have oldAbsent : (selectRoster current removed removedAt true true).applied
      admission.member.workload.node = none := by
    simp [selectRoster, revoke, selectedReplacement, absent, nextIncarnation]
  have removedSelected := selectRoster_of_accepted current removed removedAt true true revoke
  have restoredSelected := selectRoster_of_accepted (selectRoster current removed removedAt true true)
    restored restoredAt true true rejoin
  have bornFresh : (selectRoster (selectRoster current removed removedAt true true) restored restoredAt true true).applied
      admission.member.workload.node = some ⟨admission.member.workload, restored.revision⟩ := by
    rw [restoredSelected]
    simp [selectedReplacement, oldAbsent, sameCredentials, nextIncarnation]
  have newIncarnation := continued.2.2.2.2.2.1
  rw [bornFresh] at newIncarnation
  have sameRevision := congrArg Incarnation.firstRevision (Option.some.inj newIncarnation)
  change restored.revision = admission.member.firstRevision at sameRevision
  have revisionOrder : removed.revision < restored.revision := by
    have advance := rejoin.2.1
    rw [removedSelected] at advance
    exact advance
  have revokedLater := revoke.2.1
  omega

/-- The independently configured OIDC control cohort enrolls exact distinct
voting keys. Its identity commits to the roster and trust profile. -/
structure FixedRoster where
  identity : Nat
  voters : List Nat
  distinct : voters.Nodup
  size : 1 ≤ voters.length ∧ voters.length ≤ 31

def FixedRoster.majority (roster : FixedRoster) : Nat := roster.voters.length / 2 + 1

def FixedRoster.isQuorum (roster : FixedRoster) (signers : List Nat) : Prop :=
  signers.Nodup ∧ signers ⊆ roster.voters ∧ roster.majority ≤ signers.length

theorem strictMajoritiesIntersect (roster : FixedRoster) (left right : List Nat)
    (leftQuorum : roster.isQuorum left) (rightQuorum : roster.isQuorum right) :
    ∃ voter, voter ∈ left ∧ voter ∈ right := by
  classical
  by_cases separated : ∃ voter, voter ∈ left ∧ voter ∈ right
  · exact separated
  exfalso
  have unique : (left ++ right).Nodup := List.nodup_append.mpr
    ⟨leftQuorum.1, rightQuorum.1, fun voter leftMember other rightMember same =>
      separated ⟨voter, leftMember, same ▸ rightMember⟩⟩
  have combined : left ++ right ⊆ roster.voters := by
    intro voter member
    rcases List.mem_append.mp member with l | r
    · exact leftQuorum.2.1 l
    · exact rightQuorum.2.1 r
  have total := unique.length_le_of_subset combined
  have enoughLeft := leftQuorum.2.2
  have enoughRight := rightQuorum.2.2
  simp only [List.length_append] at total
  simp only [FixedRoster.majority] at enoughLeft enoughRight
  omega

theorem insufficientFixedVotersCannotAuthorize (roster : FixedRoster) (reachable signers : List Nat)
    (insufficient : reachable.length < roster.majority) (available : signers ⊆ reachable) :
    ¬ roster.isQuorum signers := by
  intro certified
  have actual := certified.1.length_le_of_subset available
  have required := certified.2.2
  omega

structure AcceptedValue where
  ballot : Nat
  value : Nat

structure ControlEvidence where
  scope : Nat
  slot : Nat
  accepted : AcceptedValue
  voters : List Nat
  authenticated : Bool

def ControlEvidence.certifiedFor (evidence : ControlEvidence) (roster : FixedRoster) : Prop :=
  evidence.scope = roster.identity ∧ evidence.authenticated = true ∧ roster.isQuorum evidence.voters

/-- Authenticated signers are bound to scope, slot, ballot and exact value.
Durable non-equivocation for one ballot is the participant obligation. -/
theorem sameBallotChoicesAgree (roster : FixedRoster) (first second : ControlEvidence)
    (firstCertified : first.certifiedFor roster) (secondCertified : second.certifiedFor roster)
    (sameSlot : first.slot = second.slot) (sameBallot : first.accepted.ballot = second.accepted.ballot)
    (oneVote : ∀ voter, voter ∈ first.voters → voter ∈ second.voters →
      first.scope = second.scope → first.slot = second.slot →
      first.accepted.ballot = second.accepted.ballot → first.accepted.value = second.accepted.value) :
    first.accepted.value = second.accepted.value := by
  obtain ⟨voter, left, right⟩ := strictMajoritiesIntersect roster first.voters second.voters
    firstCertified.2.2 secondCertified.2.2
  exact oneVote voter left right (firstCertified.1.trans secondCertified.1.symm) sameSlot sameBallot

structure PromiseEvidence where
  scope : Nat
  slot : Nat
  ballot : Nat
  voters : List Nat
  accepted : List (Nat × AcceptedValue)
  authenticated : Bool

def PromiseEvidence.certifiedFor (evidence : PromiseEvidence) (roster : FixedRoster) : Prop :=
  evidence.scope = roster.identity ∧ evidence.authenticated = true ∧ roster.isQuorum evidence.voters ∧
  ∀ voter acceptance, (voter, acceptance) ∈ evidence.accepted →
    voter ∈ evidence.voters ∧ acceptance.ballot < evidence.ballot

def PromiseEvidence.selectsHighest (evidence : PromiseEvidence) (selected : Option AcceptedValue) : Prop :=
  match selected with
  | none => evidence.accepted = []
  | some highest => (∃ voter, (voter, highest) ∈ evidence.accepted) ∧
      ∀ voter acceptance, (voter, acceptance) ∈ evidence.accepted → acceptance.ballot ≤ highest.ballot

/-- A completed prepare cannot replace an earlier chosen value with NOOP or a
new value. Durable frozen promises supply the common voter's prior acceptance.
The inductive safety hypothesis concerns earlier persistent acceptances in the
same slot. This step does not implement the underlying journal or consensus. -/
theorem laterPreparePreservesChosenValue (roster : FixedRoster) (chosen : ControlEvidence)
    (prepare : PromiseEvidence) (selected : Option AcceptedValue)
    (chosenCertified : chosen.certifiedFor roster) (prepareCertified : prepare.certifiedFor roster)
    (sameSlot : chosen.slot = prepare.slot) (highestVerified : prepare.selectsHighest selected)
    (retained : ∀ voter, voter ∈ chosen.voters → voter ∈ prepare.voters →
      chosen.scope = prepare.scope → chosen.slot = prepare.slot →
      ∃ acceptance, (voter, acceptance) ∈ prepare.accepted ∧ chosen.accepted.ballot ≤ acceptance.ballot)
    (interveningSafe : ∀ voter acceptance, (voter, acceptance) ∈ prepare.accepted →
      chosen.accepted.ballot ≤ acceptance.ballot → acceptance.ballot < prepare.ballot →
      acceptance.value = chosen.accepted.value) :
    ∃ acceptance, selected = some acceptance ∧ acceptance.value = chosen.accepted.value := by
  obtain ⟨voter, oldVote, newPromise⟩ := strictMajoritiesIntersect roster chosen.voters prepare.voters
    chosenCertified.2.2 prepareCertified.2.2.1
  obtain ⟨prior, inPromises, lower⟩ := retained voter oldVote newPromise
    (chosenCertified.1.trans prepareCertified.1.symm) sameSlot
  cases selected with
  | none =>
    change prepare.accepted = [] at highestVerified
    simp [highestVerified] at inPromises
  | some highest =>
    obtain ⟨⟨signer, highestPromised⟩, maximal⟩ := highestVerified
    exact ⟨highest, rfl, interveningSafe signer highest highestPromised
      (Nat.le_trans lower (maximal _ _ inPromises)) (prepareCertified.2.2.2 _ _ highestPromised).2⟩

end Lantern.HA.Membership
