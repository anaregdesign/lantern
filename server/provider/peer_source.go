package provider

import "github.com/anaregdesign/lantern/server/replication"

// PeerResolver supplies one optional PeerSource to readiness, Pump and
// anti-entropy. Server HA supplies the signed workload source.
type PeerResolver struct {
	Source replication.PeerSource
}
