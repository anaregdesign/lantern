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
