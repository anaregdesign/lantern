import Std

namespace Lantern.Contract

inductive Topology where
  | standalone
  | replicated
  deriving DecidableEq

inductive Authority where
  | publicClient
  | signedPeer
  | localOperator
  deriving DecidableEq

/-- The target has separate entry points for a public graph export, private
    state transfer, and local physical recovery. -/
inductive Transfer where
  | graphExport
  | peerSnapshot
  | physicalRestore
  deriving DecidableEq

structure Admission where
  topology : Topology
  authority : Authority
  transfer : Transfer
  version : Nat
  currentVersion : Nat
  bindingVerified : Bool
  budgetHeld : Bool

def mayTransfer (input : Admission) : Prop :=
  input.version = input.currentVersion ∧ input.bindingVerified = true ∧ input.budgetHeld = true ∧
    match input.transfer with
    | .graphExport => input.authority = .publicClient
    | .peerSnapshot => input.authority = .signedPeer ∧ input.topology = .replicated
    | .physicalRestore => input.authority = .localOperator

/-- Graph export grants no authority to select state at the receiver. -/
def maySelect (input : Admission) : Prop :=
  mayTransfer input ∧ input.transfer ≠ .graphExport

theorem unsupported_version_refused (input : Admission)
    (unsupported : input.version ≠ input.currentVersion) : ¬ mayTransfer input :=
  fun admitted => unsupported admitted.1

theorem public_export_cannot_select (input : Admission)
    (isPublic : input.authority = .publicClient) : ¬ maySelect input := by
  intro selected
  rcases selected with ⟨⟨_, _, _, grants⟩, privateTransfer⟩
  cases h : input.transfer with
  | graphExport => exact privateTransfer h
  | peerSnapshot =>
    rw [h] at grants
    exact (by decide : Authority.publicClient ≠ .signedPeer) (isPublic.symm.trans grants.1)
  | physicalRestore =>
    rw [h] at grants
    exact (by decide : Authority.publicClient ≠ .localOperator) (isPublic.symm.trans grants)

theorem peer_selection_requires_replication (input : Admission) (selected : maySelect input)
    (peer : input.transfer = .peerSnapshot) :
    input.authority = .signedPeer ∧ input.topology = .replicated := by
  have grants := selected.1.2.2.2
  rwa [peer] at grants

theorem rejected_selection_preserves_cut (input : Admission) (current candidate : Nat)
    [Decidable (maySelect input)] (refused : ¬ maySelect input) :
    (if maySelect input then candidate else current) = current :=
  ite_eq_right refused

inductive ChangeStream where
  | scopedWatch
  | nativeRelay

/-- Current Data admission and the scoped request binding (including any resume
checkpoint) are checked by the public adapter. Native Relay is a peer route. -/
def mayOpenChangeStream (stream : ChangeStream) (authority : Authority) (topology : Topology)
    (bindingVerified : Bool) : Prop :=
  bindingVerified = true ∧
    match stream with
    | .scopedWatch => authority = .publicClient
    | .nativeRelay => authority = .signedPeer ∧ topology = .replicated

theorem native_relay_requires_signed_peer (authority : Authority) (topology : Topology)
    (binding : Bool) (opened : mayOpenChangeStream .nativeRelay authority topology binding) :
    authority = .signedPeer ∧ topology = .replicated ∧ binding = true :=
  ⟨opened.2.1, opened.2.2, opened.1⟩

theorem scoped_watch_requires_verified_binding (topology : Topology) :
    ¬ mayOpenChangeStream .scopedWatch .publicClient topology false := by
  simp [mayOpenChangeStream]

inductive RelayProjection where
  | nativeMutation
  | identityOnly
  | unknown

def mayOpenNativeRelay (authority : Authority) (topology : Topology) (bindingVerified : Bool)
    (projection : RelayProjection) (binary bootstrap : Bool) : Prop :=
  mayOpenChangeStream .nativeRelay authority topology bindingVerified ∧
    projection = .nativeMutation ∧ binary = true ∧ bootstrap = false

theorem native_relay_requires_binary_mutation (authority : Authority) (topology : Topology)
    (binding : Bool) (projection : RelayProjection) (binary bootstrap : Bool)
    (opened : mayOpenNativeRelay authority topology binding projection binary bootstrap) :
    projection = .nativeMutation ∧ binary = true ∧ bootstrap = false :=
  opened.2

end Lantern.Contract
