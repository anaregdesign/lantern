package replication

// LifecycleObserver receives replication state used to determine readiness.
// A completed peer handshake or Snapshot install marks bootstrap complete.
// Anti-entropy reports per-origin gaps and clears them after successful catch-up.
type LifecycleObserver interface {
	MarkBootstrapped()
	SetLag(peer, origin string, gap uint64)
	SetSearchConfig(peer string, matched bool)
}

type nopLifecycle struct{}

func (nopLifecycle) MarkBootstrapped()             {}
func (nopLifecycle) SetLag(string, string, uint64) {}
func (nopLifecycle) SetSearchConfig(string, bool)  {}

// PeerObservation owns telemetry from one already-started interaction with a
// signed member. A nonempty origin denotes that peer's current graph lag.
// The source may silently discard observations from a retired interaction.
type PeerObservation func(origin string, gap uint64, record func())

type peerObservationSource interface {
	ObservePeer(peer string) PeerObservation
}

func capturePeerObservation(source PeerSource, peer string) PeerObservation {
	if signed, ok := source.(peerObservationSource); ok {
		return signed.ObservePeer(peer)
	}
	return nil
}

func (p PeerObservation) record(record func()) {
	if p == nil {
		record()
	} else {
		p("", 0, record)
	}
}
