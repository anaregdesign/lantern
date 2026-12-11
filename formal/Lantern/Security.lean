import Lantern.Graph

namespace Lantern.Security

inductive Mode where
  | off | oidc
  deriving DecidableEq

inductive SecurityInput where
  | absent | valid | malformed
  deriving DecidableEq

structure StartupEvidence where
  input : SecurityInput
  materialValid : Bool
  stateValid : Bool
  reconciled : Bool

/-- Valid input, certified material/state and configuration reconciliation
are separate observations; unread native files cannot supply current input. -/
def startupAllowed (mode : Mode) (evidence : StartupEvidence) : Prop :=
  match mode with
  | .off => evidence.input = .absent
  | .oidc => evidence.input = .valid ∧ evidence.materialValid = true ∧
      evidence.stateValid = true ∧ evidence.reconciled = true

theorem off_refuses_present_security_input (evidence : StartupEvidence)
    (present : evidence.input ≠ .absent) : ¬ startupAllowed .off evidence :=
  present

theorem oidc_refuses_incomplete_or_unreconciled_state (evidence : StartupEvidence)
    (invalid : evidence.input ≠ .valid ∨ evidence.materialValid = false ∨
      evidence.stateValid = false ∨ evidence.reconciled = false) :
    ¬ startupAllowed .oidc evidence := by
  rintro ⟨input, material, state, reconciled⟩
  rcases invalid with missing | badMaterial | badState | stale
  · exact missing input
  · simp [badMaterial] at material
  · simp [badState] at state
  · simp [stale] at reconciled

structure Window where
  lower : Nat
  upper : Nat
  deriving DecidableEq

def Window.fits (clock : Window) (start expiry : Nat) : Prop :=
  start ≤ clock.lower ∧ clock.lower ≤ clock.upper ∧ clock.upper < expiry

theorem expiry_equality_refuses (clock : Window) (start expiry : Nat)
    (atExpiry : clock.upper = expiry) : ¬ clock.fits start expiry := by
  simp [Window.fits, atExpiry]

structure WorkloadEvidence where
  member : Nat
  domain : Nat
  generation : Nat
  certification : Bool
  verifiedChannel : Bool
  start : Nat
  expiry : Nat

/-- Workload evidence comes from mTLS, the exact enrolled workload key and the
signed private membership verifier. A public Role is never an input. -/
def peerAllowed (_ : Mode) (expectedMember domain generation : Nat) (clock : Window)
    (peer : WorkloadEvidence) : Prop :=
  peer.member = expectedMember ∧ peer.domain = domain ∧ peer.generation = generation ∧
    peer.certification = true ∧ peer.verifiedChannel = true ∧ clock.fits peer.start peer.expiry

theorem private_membership_has_same_requirements_in_both_modes
    (member domain generation : Nat) (clock : Window) (peer : WorkloadEvidence) :
    peerAllowed .off member domain generation clock peer ↔
      peerAllowed .oidc member domain generation clock peer := Iff.rfl

theorem public_access_cannot_supply_missing_private_membership
    (mode : Mode) (member domain generation : Nat) (clock : Window) (peer : WorkloadEvidence)
    (missing : peer.certification = false) :
    ¬ peerAllowed mode member domain generation clock peer := by
  simp [peerAllowed, missing]

abbrev Name := List UInt8

inductive Identity where
  | oidc (issuer subject : Name)
  | machine (name : Name)
  deriving DecidableEq

inductive TokenProfile where
  | apiAccess | browserCode | nativeProvider
  deriving DecidableEq

structure TokenTrust where
  issuer : Name
  audience : Name
  clientProfile : Name
  configuration : Nat
  profile : TokenProfile

/-- Issuer metadata identifies an allowlisted verifier. Signature and protocol
proof attest checks of the original claims and profile-specific evidence. -/
structure TokenEvidence where
  issuer : Name
  subject : Name
  audience : Name
  clientProfile : Name
  configuration : Nat
  profile : TokenProfile
  signature : Bool
  protocolProof : Bool
  issued : Nat
  notBefore : Option Nat
  expires : Nat
  authTime : Option Nat

def tokenValid (trust : TokenTrust) (token : TokenEvidence) (clock : Window) : Prop :=
  token.issuer = trust.issuer ∧ token.audience = trust.audience ∧
    token.clientProfile = trust.clientProfile ∧ token.configuration = trust.configuration ∧
    token.profile = trust.profile ∧ token.signature = true ∧ token.protocolProof = true ∧
    clock.fits (max token.issued (token.notBefore.getD token.issued)) token.expires ∧
    (∀ signed ∈ token.authTime, signed ≤ token.issued ∧ signed ≤ clock.lower)

def tokenIdentity (token : TokenEvidence) : Identity :=
  .oidc token.issuer token.subject

theorem verified_token_binds_issuer_audience_profile_and_identity
    (trust : TokenTrust) (token : TokenEvidence) (clock : Window)
    (valid : tokenValid trust token clock) :
    token.audience = trust.audience ∧ token.clientProfile = trust.clientProfile ∧
      token.profile = trust.profile ∧ tokenIdentity token = .oidc trust.issuer token.subject := by
  rcases valid with ⟨issuer, audience, clientProfile, _, profile, _⟩
  exact ⟨audience, clientProfile, profile, congrArg (fun issuer => Identity.oidc issuer token.subject) issuer⟩

theorem browser_token_cannot_authenticate_an_api_token_request
    (trust : TokenTrust) (token : TokenEvidence) (clock : Window)
    (api : trust.profile = .apiAccess) (browser : token.profile = .browserCode) :
    ¬ tokenValid trust token clock := by
  intro valid
  rcases valid with ⟨_, _, _, _, profile, _⟩
  rw [api, browser] at profile
  cases profile

inductive ActorClass where
  | human | machine | unresolved
  deriving DecidableEq

def bearerActor (bindingQualified exactEnrolled : Bool) : ActorClass :=
  if bindingQualified && exactEnrolled then .human else .unresolved

theorem bearer_needs_both_enrollment_and_provider_qualification
    (bindingQualified exactEnrolled : Bool) :
    bearerActor bindingQualified exactEnrolled = .human ↔
      bindingQualified = true ∧ exactEnrolled = true := by
  cases bindingQualified <;> cases exactEnrolled <;> decide

inductive SessionProfile where
  | browserCookie | nativeBearer
  deriving DecidableEq

structure Session where
  actor : Identity
  profile : SessionProfile
  digest : Nat
  issuerRevision : Nat
  clientProfile : Name
  serviceOrigin : Name
  lineage : Nat
  created : Nat
  expires : Nat
  revoked : Bool
  deriving DecidableEq

def Session.valid (selected carried : Session) (channel : SessionProfile) (clock : Window) : Prop :=
  carried = selected ∧ carried.profile = channel ∧ carried.revoked = false ∧
    clock.fits carried.created carried.expires

theorem session_replacement_and_wrong_transport_refuse
    (selected carried : Session) (channel : SessionProfile) (clock : Window)
    (stale : carried ≠ selected ∨ carried.profile ≠ channel) :
    ¬ selected.valid carried channel clock := by
  rintro ⟨exactSession, exactChannel, _, _⟩
  exact stale.elim (· exactSession) (· exactChannel)

inductive Permission where
  | read | write
  deriving DecidableEq

/-- Prefixes select data. These four typed resources are global. Operations
and schema have only one allowed permission. -/
inductive ManagementResource where
  | security | settings | operations | schema
  deriving DecidableEq

inductive Selector where
  | literal (keyPrefix : Name)
  | personal
  deriving DecidableEq

inductive Rule where
  | data (permission : Permission) (selector : Selector)
  | global (permission : Permission) (resource : ManagementResource)
  deriving DecidableEq

abbrev Roles := List (List Rule)

def matchesPrefix (keyPrefix key : Name) : Prop := ∃ suffix, key = keyPrefix ++ suffix

def Selector.selects (uid : Option Name) (selector : Selector) (key : Name) : Prop :=
  match selector with
  | .literal keyPrefix => matchesPrefix keyPrefix key
  | .personal => ∃ keyPrefix, uid = some keyPrefix ∧ matchesPrefix keyPrefix key

def permitsData (roles : Roles) (uid : Option Name) (p : Permission) (key : Name) : Prop :=
  ∃ role ∈ roles, ∃ selector, .data p selector ∈ role ∧ selector.selects uid key

def permitsGlobal (roles : Roles) (p : Permission) (r : ManagementResource) : Prop :=
  (p = .read ∨ r = .security ∨ r = .settings) ∧ ∃ role ∈ roles, .global p r ∈ role

theorem roles_union_independent_data_grants (left right : Roles) (uid : Option Name)
    (p : Permission) (key : Name) :
    permitsData (left ++ right) uid p key ↔ permitsData left uid p key ∨ permitsData right uid p key := by
  constructor
  · rintro ⟨role, member, selector, rule, scope⟩
    rcases List.mem_append.mp member with l | r
    · exact Or.inl ⟨role, l, selector, rule, scope⟩
    · exact Or.inr ⟨role, r, selector, rule, scope⟩
  · rintro (⟨role, member, selector, rule, scope⟩ | ⟨role, member, selector, rule, scope⟩)
    · exact ⟨role, List.mem_append.mpr (Or.inl member), selector, rule, scope⟩
    · exact ⟨role, List.mem_append.mpr (Or.inr member), selector, rule, scope⟩

theorem missing_roles_grant_no_data (uid : Option Name) (p : Permission) (key : Name) :
    ¬ permitsData [] uid p key := by simp [permitsData]

theorem no_personal_scope_without_trusted_uid (key : Name) :
    ¬ Selector.selects none .personal key := by simp [Selector.selects]

theorem empty_literal_prefix_selects_all_logical_keys (key : Name) :
    Selector.selects none (.literal []) key := ⟨key, rfl⟩

theorem read_only_global_resources_refuse_writes (roles : Roles) :
    ¬ permitsGlobal roles .write .operations ∧ ¬ permitsGlobal roles .write .schema := by
  simp [permitsGlobal]

def exactAllowed (roles : Roles) (uid : Option Name) (p : Permission) (keys : List Name) : Prop :=
  ∀ key ∈ keys, permitsData roles uid p key

theorem denied_identity_refuses_entire_exact_request
    (roles : Roles) (uid : Option Name) (p : Permission) (keys : List Name) (key : Name)
    (present : key ∈ keys) (denied : ¬ permitsData roles uid p key) :
    ¬ exactAllowed roles uid p keys := fun allowed => denied (allowed key present)

theorem rr_can_be_granted_by_different_roles
    (left right : Roles) (uid : Option Name) (tail head : Name)
    (tailRead : permitsData left uid .read tail) (headRead : permitsData right uid .read head) :
    permitsData (left ++ right) uid .read tail ∧ permitsData (left ++ right) uid .read head := by
  exact ⟨(roles_union_independent_data_grants left right uid .read tail).mpr (Or.inl tailRead),
    (roles_union_independent_data_grants left right uid .read head).mpr (Or.inr headRead)⟩

/-- Use the same captured Role image for the independent Graph disclosure and
mutation predicates. -/
noncomputable def endpointGrant (roles : Roles) (uid : Option Name) (key : Name) : Graph.Grant := by
  classical
  exact ⟨decide (permitsData roles uid .read key), decide (permitsData roles uid .write key)⟩

theorem rr_authority_uses_the_union_and_does_not_require_vertex_write
    (left right : Roles) (uid : Option Name) (tail head : Name)
    (tailRead : permitsData left uid .read tail) (headRead : permitsData right uid .read head) :
    Graph.edgeMayMutate .rr (endpointGrant (left ++ right) uid tail)
      (endpointGrant (left ++ right) uid head) = true := by
  classical
  obtain ⟨tailReadable, headReadable⟩ := rr_can_be_granted_by_different_roles left right uid tail head tailRead headRead
  simp [endpointGrant, Graph.edgeMayMutate, tailReadable, headReadable]

theorem unreadable_endpoint_blinds_even_an_authorized_write (mode : Graph.MutationMode)
    (roles : Roles) (uid : Option Name) (tail head : Name) (before after : Name)
    (_mutate : Graph.edgeMayMutate mode (endpointGrant roles uid tail) (endpointGrant roles uid head) = true)
    (hidden : ¬ permitsData roles uid .read tail ∨ ¬ permitsData roles uid .read head) :
    Graph.discloseEdge (endpointGrant roles uid tail) (endpointGrant roles uid head) before =
      Graph.discloseEdge (endpointGrant roles uid tail) (endpointGrant roles uid head) after := by
  classical
  apply Graph.blind_edge_result_reveals_no_effect
  rcases hidden with h | h <;> simp [Graph.edgeMayDisclose, endpointGrant, h]

/-- Component equality stands for equality of the fully encoded current profile,
native semantic cut and opaque credential commitment. -/
structure Cut where
  profile : Name
  generation : Nat
  logPosition : Nat
  revision : Nat
  policy : Name
  fingerprint : Name
  deriving DecidableEq

structure Credential where
  actor : Identity
  actorClass : ActorClass
  lineage : Nat
  evidence : Name
  start : Nat
  expires : Nat
  browserReadOnly : Bool
  deriving DecidableEq

structure Authority where
  cut : Cut
  credential : Credential
  now : Window
  elapsedUpperNs : Nat
  operational : Bool
  renewed : Bool
  start : Nat
  expiry : Nat

structure Admission where
  cut : Cut
  credential : Credential
  deriving DecidableEq

/-- Operational and renewed are observations from the actual installed native
owner, including configured intent agreement, installed prefix, active
workload membership, clock and a valid same-prefix renewal certificate. -/
def Authority.accepts (authority : Authority) (admission : Admission) : Prop :=
  authority.operational = true ∧ authority.renewed = true ∧
    authority.elapsedUpperNs < 15000000000 ∧ authority.cut = admission.cut ∧
    authority.credential = admission.credential ∧
    authority.now.fits (max authority.start admission.credential.start)
      (min authority.expiry admission.credential.expires)

structure OutputUnit where
  admission : Admission
  scope : Name
  recipient : Nat
  sequence : Nat
  headers : Name
  body : Name
  deriving DecidableEq

/-- The writer supplies a fresh bounded unit and a typed, same-cut grant for
that unit. Byte charge is reserved before authorization and held to handoff. -/
def releaseAllowed (authority : Authority) (expectedRecipient expectedSequence limit : Nat)
    (permit : OutputUnit → Prop) (unit : OutputUnit) : Prop :=
  authority.accepts unit.admission ∧ permit unit ∧ unit.recipient = expectedRecipient ∧
    unit.sequence = expectedSequence ∧ unit.headers.length + unit.body.length ≤ limit

theorem policy_advance_blocks_release_of_old_output
    (authority : Authority) (recipient seq limit : Nat) (permit : OutputUnit → Prop)
    (unit : OutputUnit) (drift : authority.cut.revision ≠ unit.admission.cut.revision) :
    ¬ releaseAllowed authority recipient seq limit permit unit := by
  rintro ⟨⟨_, _, _, cut, _, _⟩, _⟩
  exact drift (congrArg Cut.revision cut)

theorem authority_refuses_at_native_lease_boundary (authority : Authority) (admission : Admission)
    (expired : 15000000000 ≤ authority.elapsedUpperNs) :
    ¬ authority.accepts admission := by
  rintro ⟨_, _, live, _⟩
  exact Nat.not_lt_of_ge expired live

theorem renewed_authority_does_not_extend_credential_expiry
    (authority : Authority) (admission : Admission)
    (expired : admission.credential.expires ≤ authority.now.upper) :
    ¬ authority.accepts admission := by
  rintro ⟨_, _, _, _, _, valid⟩
  exact Nat.not_lt_of_ge expired (Nat.lt_of_lt_of_le valid.2.2 (Nat.min_le_right _ _))

structure ApprovedOutput where
  unit : OutputUnit
  deriving DecidableEq

noncomputable def authorizeOutput (authority : Authority) (recipient seq limit : Nat)
    (permit : OutputUnit → Prop) (unit : OutputUnit) : Option ApprovedOutput := by
  classical
  exact if releaseAllowed authority recipient seq limit permit unit then some ⟨unit⟩ else none

theorem authorization_binds_exact_unit (authority : Authority) (recipient seq limit : Nat)
    (permit : OutputUnit → Prop) (unit : OutputUnit) (approved : ApprovedOutput)
    (granted : authorizeOutput authority recipient seq limit permit unit = some approved) :
    approved.unit = unit := by
  classical
  by_cases allowed : releaseAllowed authority recipient seq limit permit unit
  · have units : ⟨unit⟩ = approved := by simpa [authorizeOutput, allowed] using granted
    exact (congrArg ApprovedOutput.unit units).symm
  · simp [authorizeOutput, allowed] at granted

abbrev Policy := Identity → Roles

def effectiveControlExpansion (before after : Policy) : Prop :=
  ∃ actor resource, permitsGlobal (after actor) .write resource ∧
    ¬ permitsGlobal (before actor) .write resource

theorem effective_grant_to_any_principal_is_control_expansion
    (before after : Policy) (actor : Identity) (resource : ManagementResource)
    (nowAllowed : permitsGlobal (after actor) .write resource)
    (wasDenied : ¬ permitsGlobal (before actor) .write resource) :
    effectiveControlExpansion before after := ⟨actor, resource, nowAllowed, wasDenied⟩

structure Change where
  actor : Identity
  lineage : Nat
  original : Name
  intent : Name
  reviewedCut : Cut
  owner : Nat
  earliestSignedSecond : Nat
  changesIssuerTrust : Bool

structure Purpose where
  actor : Identity
  lineage : Nat
  original : Name
  intent : Name
  reviewedCut : Cut
  owner : Nat
  verifiedSignedAuthentication : Bool
  signedSecond : Nat
  approvedAfter : Nat
  expires : Nat
  used : Bool

def Purpose.matches (proof : Purpose) (change : Change) (clock : Window) : Prop :=
  proof.actor = change.actor ∧ proof.lineage = change.lineage ∧ proof.original = change.original ∧
    proof.intent = change.intent ∧ proof.reviewedCut = change.reviewedCut ∧
    proof.owner = change.owner ∧ proof.used = false ∧ proof.verifiedSignedAuthentication = true ∧
    change.earliestSignedSecond ≤ proof.signedSecond ∧ proof.signedSecond ≤ proof.approvedAfter ∧
    clock.fits proof.approvedAfter proof.expires

def highImpact (change : Change) (before after : Policy) : Prop :=
  change.changesIssuerTrust = true ∨ effectiveControlExpansion before after

def managementRead (authority : Authority) (admission : Admission)
    (roles : Roles) (resource : ManagementResource) : Prop :=
  authority.accepts admission ∧ permitsGlobal roles .read resource

theorem management_reference_does_not_require_human_class
    (authority : Authority) (admission : Admission) (roles : Roles) (resource : ManagementResource)
    (current : authority.accepts admission) (allowed : permitsGlobal roles .read resource) :
    managementRead authority admission roles resource := ⟨current, allowed⟩

def managementMutation (authority : Authority) (admission : Admission) (change : Change)
    (resources : List ManagementResource) (before after : Policy) (proof : Option Purpose) : Prop :=
  authority.accepts admission ∧ admission.credential.actorClass = .human ∧
    admission.credential.browserReadOnly = false ∧
    admission.credential.actor = change.actor ∧ admission.credential.lineage = change.lineage ∧
    admission.cut = change.reviewedCut ∧ resources ≠ [] ∧
    (∀ resource ∈ resources, permitsGlobal (before change.actor) .write resource) ∧
    (highImpact change before after → ∃ value ∈ proof, value.matches change authority.now)

theorem machines_and_unresolved_actors_cannot_mutate_management
    (authority : Authority) (admission : Admission) (change : Change)
    (resources : List ManagementResource) (before after : Policy) (proof : Option Purpose)
    (nonhuman : admission.credential.actorClass ≠ .human) :
    ¬ managementMutation authority admission change resources before after proof := by
  rintro ⟨_, human, _⟩
  exact nonhuman human

theorem high_impact_change_requires_exact_post_review_purpose
    (authority : Authority) (admission : Admission) (change : Change)
    (resources : List ManagementResource) (before after : Policy) (proof : Option Purpose)
    (high : highImpact change before after)
    (allowed : managementMutation authority admission change resources before after proof) :
    ∃ value ∈ proof, value.matches change authority.now := by
  rcases allowed with ⟨_, _, _, _, _, _, _, _, qualified⟩
  exact qualified high

theorem used_or_different_intent_purpose_refuses
    (purpose : Purpose) (change : Change) (clock : Window)
    (invalid : purpose.intent ≠ change.intent ∨ purpose.used = true) :
    ¬ purpose.matches change clock := by
  rintro ⟨_, _, _, intent, _, _, unused, _⟩
  rcases invalid with wrong | used
  · exact wrong intent
  · simp [used] at unused

inductive ManagementResult where
  | recoverOriginal (bytes : Name)
  | applyNew
  | refused
  deriving DecidableEq

/-- An Original lookup is valid only if ID and intent match. An unknown or
uncertain dispatch is independently ineligible as new work. -/
def settleManagement (original : Option Name) (readOriginal knownNew mayApply : Bool) : ManagementResult :=
  match original with
  | some bytes => if readOriginal then .recoverOriginal bytes else .refused
  | none => if knownNew && mayApply then .applyNew else .refused

theorem known_original_never_applies_a_second_effect
    (original : Name) (readOriginal knownNew mayApply : Bool) :
    settleManagement (some original) readOriginal knownNew mayApply ≠ .applyNew := by
  cases readOriginal <;> simp [settleManagement]

theorem uncertainty_does_not_authorize_redispatch (readOriginal mayApply : Bool) :
    settleManagement none readOriginal false mayApply = .refused := by
  simp [settleManagement]

inductive IssuanceKind where
  | browserLogin | nativeLogin | browserRegistration | nativeRegistration
  deriving DecidableEq

def IssuanceKind.sessionProfile : IssuanceKind → SessionProfile
  | .browserLogin | .browserRegistration => .browserCookie
  | .nativeLogin | .nativeRegistration => .nativeBearer

def IssuanceKind.isRegistration : IssuanceKind → Bool
  | .browserRegistration | .nativeRegistration => true
  | .browserLogin | .nativeLogin => false

structure Issuance where
  kind : IssuanceKind
  identity : Identity
  issuerRevision : Nat
  clientProfile : Name
  credentialOrigin : Name
  verifiedProviderEvent : Bool
  transactionUnused : Bool
  registrationEnabled : Bool
  eligibleIdentityAbsent : Bool
  exactRegistrationProfile : Bool

/-- A verified login or registration completion may propose this credential.
The caller owns consumption of the input attempt; committing the proposed
credential is a separate event. -/
def proposesSession (evidence : Issuance) (session : Session) : Prop :=
  evidence.verifiedProviderEvent = true ∧ evidence.transactionUnused = true ∧
    session.actor = evidence.identity ∧ session.issuerRevision = evidence.issuerRevision ∧
    session.profile = evidence.kind.sessionProfile ∧ session.revoked = false ∧
    session.expires = session.created + (8 * 60 * 60) ∧
    (session.profile = .nativeBearer →
      session.clientProfile = evidence.clientProfile ∧ session.serviceOrigin = evidence.credentialOrigin) ∧
    (evidence.kind.isRegistration = true → evidence.registrationEnabled = true ∧
      evidence.eligibleIdentityAbsent = true ∧ evidence.exactRegistrationProfile = true)

def issuedSessionOutput (authority : Authority) (admission : Admission) (proposal : Session)
    (installed : Option Session) (applied : Bool) : Prop :=
  applied = true ∧ installed = some proposal ∧ authority.accepts admission ∧
    admission.credential.actor = proposal.actor ∧ admission.credential.lineage = proposal.lineage ∧
    authority.now.fits proposal.created proposal.expires

theorem registration_refuses_without_current_exact_profile
    (evidence : Issuance) (session : Session) (registration : evidence.kind.isRegistration = true)
    (excluded : evidence.registrationEnabled = false ∨ evidence.exactRegistrationProfile = false) :
    ¬ proposesSession evidence session := by
  rintro ⟨_, _, _, _, _, _, _, _, eligible⟩
  obtain ⟨enabled, _, exactProfile⟩ := eligible registration
  rcases excluded with disabled | otherProfile
  · simp [disabled] at enabled
  · simp [otherProfile] at exactProfile

theorem session_issuance_output_requires_applied_exact_credential_and_current_cut
    (authority : Authority) (admission : Admission) (proposal : Session) (installed : Option Session)
    (applied : Bool) (released : issuedSessionOutput authority admission proposal installed applied) :
    applied = true ∧ installed = some proposal ∧ authority.cut = admission.cut := by
  rcases released with ⟨selected, exactCredential, ⟨_, _, _, cut, _⟩, _⟩
  exact ⟨selected, exactCredential, cut⟩

structure MachineCredential where
  digest : Name
  machine : Name
  created : Nat
  expires : Nat
  deriving DecidableEq

def MachineCredential.validFor (credential : MachineCredential) (machine : Name)
    (clock : Window) : Prop :=
  credential.machine = machine ∧ clock.fits credential.created credential.expires ∧
    credential.expires ≤ credential.created + (90 * 24 * 60 * 60)

structure MachineCredentialCut where
  cut : Cut
  nativePrefix : Name
  slot : Nat
  deriving DecidableEq

structure MachineCredentialChange where
  reviewed : MachineCredentialCut
  machine : Name
  predecessor : Option Name
  replacement : Option MachineCredential
  start : Nat
  expires : Nat
  deriving DecidableEq

structure MachineOperatorProof where
  signed : MachineCredentialChange
  enrolledOperator : Bool
  signatureVerified : Bool

abbrev MachineCredentials := Name → Option MachineCredential

/-- Typed inputs are the digest-only signed change and the certified native
predecessor. Signature verification and custody are external premises. -/
def machineCredentialChangeAllowed (installed : MachineCredentialCut)
    (credentials : MachineCredentials) (active : Name → Bool) (clock : Window)
    (change : MachineCredentialChange) (proof : MachineOperatorProof) : Prop :=
  installed = change.reviewed ∧ proof.signed = change ∧ proof.enrolledOperator = true ∧
    proof.signatureVerified = true ∧ clock.fits change.start change.expires ∧
    (change.predecessor ≠ none ∨ change.replacement ≠ none) ∧
    (∀ digest ∈ change.predecessor, ∃ old, credentials digest = some old ∧
      old.machine = change.machine) ∧
    (∀ replacement ∈ change.replacement, replacement.validFor change.machine clock ∧
      active change.machine = true ∧ credentials replacement.digest = none ∧
      change.predecessor ≠ some replacement.digest)

def machineCredentialsAfter (credentials : MachineCredentials) (change : MachineCredentialChange) :
    MachineCredentials :=
  fun digest =>
    match change.replacement with
    | some replacement =>
      if replacement.digest = digest then some replacement
      else if change.predecessor = some digest then none else credentials digest
    | none => if change.predecessor = some digest then none else credentials digest

theorem machine_credential_change_requires_exact_operator_and_prefix
    (installed : MachineCredentialCut) (credentials : MachineCredentials) (active : Name → Bool)
    (clock : Window) (change : MachineCredentialChange) (proof : MachineOperatorProof)
    (invalid : installed.nativePrefix ≠ change.reviewed.nativePrefix ∨ installed.slot ≠ change.reviewed.slot ∨
      proof.signed ≠ change ∨ proof.enrolledOperator = false ∨ proof.signatureVerified = false) :
    ¬ machineCredentialChangeAllowed installed credentials active clock change proof := by
  rintro ⟨reviewed, exact, operator, signature, _⟩
  rcases invalid with stalePrefix | slot | intent | signer | verified
  · exact stalePrefix (congrArg MachineCredentialCut.nativePrefix reviewed)
  · exact slot (congrArg MachineCredentialCut.slot reviewed)
  · exact intent exact
  · simp [signer] at operator
  · simp [verified] at signature

theorem machine_credential_change_retires_exact_predecessor
    (installed : MachineCredentialCut) (credentials : MachineCredentials) (active : Name → Bool)
    (clock : Window) (change : MachineCredentialChange) (proof : MachineOperatorProof)
    (allowed : machineCredentialChangeAllowed installed credentials active clock change proof)
    (digest : Name) (predecessor : change.predecessor = some digest) :
    machineCredentialsAfter credentials change digest = none := by
  rcases allowed with ⟨_, _, _, _, _, _, _, replacementAllowed⟩
  cases selected : change.replacement with
  | none => simp [machineCredentialsAfter, selected, predecessor]
  | some replacement =>
    have valid := replacementAllowed replacement (by simp [selected])
    have distinct : replacement.digest ≠ digest := by
      intro same
      exact valid.2.2.2 (by simp [predecessor, same])
    simp [machineCredentialsAfter, selected, predecessor, distinct]

theorem machine_credential_change_selects_exact_replacement
    (installed : MachineCredentialCut) (credentials : MachineCredentials) (active : Name → Bool)
    (clock : Window) (change : MachineCredentialChange) (proof : MachineOperatorProof)
    (allowed : machineCredentialChangeAllowed installed credentials active clock change proof)
    (replacement : MachineCredential) (selected : change.replacement = some replacement) :
    machineCredentialsAfter credentials change replacement.digest = some replacement ∧
      replacement.validFor change.machine clock := by
  rcases allowed with ⟨_, _, _, _, _, _, _, replacementAllowed⟩
  exact ⟨by simp [machineCredentialsAfter, selected], (replacementAllowed replacement (by simp [selected])).1⟩

theorem machine_credential_change_preserves_unrelated_records
    (credentials : MachineCredentials) (change : MachineCredentialChange) (digest : Name)
    (unrelatedPredecessor : change.predecessor ≠ some digest)
    (unrelatedReplacement : ∀ replacement ∈ change.replacement, replacement.digest ≠ digest) :
    machineCredentialsAfter credentials change digest = credentials digest := by
  cases selected : change.replacement with
  | none => simp [machineCredentialsAfter, selected, unrelatedPredecessor]
  | some replacement =>
    have unrelated := unrelatedReplacement replacement (by simp [selected])
    simp [machineCredentialsAfter, selected, unrelatedPredecessor, unrelated]

end Lantern.Security
