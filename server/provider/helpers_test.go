package provider

import (
	"os"
	"testing"

	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

func testEnvironmentReader() *envconfig.Reader {
	return envconfig.NewReader(os.Environ())
}

func constructReplicationBinding(t *testing.T, manager *ManagedOperationalRuntime, config *Config, primary *dataruntime.Executor, certified runtimeCertified, search managedSearchCertified) (managedReplicationCertified, error) {
	t.Helper()
	installer, err := NewSnapshotInstallerSelection(config.Receipts, config.GraphSnapshotSpool, config.PeerPlane,
		config.Cache, config.Search, certified.runtime, primary, nil, certified)
	if err != nil {
		return managedReplicationCertified{}, err
	}
	return NewManagedReplicationRuntime(t.Context(), manager, config.Peer, config.AntiEntropy, nil, config.Replication, nil, primary, certified.runtime.GraphCache(), nil, nil, nil, nil, installer, certified, search)
}
