package provider

import (
	"context"
	"errors"
	"reflect"

	"github.com/anaregdesign/lantern/server/internal/security"
)

// NewWorkloadPeerIdentity composes the private identity with its time lease.
// A prepared OFF peer keeps its existing owner and the caller's early cleanup.
func NewWorkloadPeerIdentity(ctx context.Context, cfg PeerPlaneConfig, runtime *SecurityRuntime, prepared *PeerIdentityRuntime) (*PeerIdentityRuntime, func(), error) {
	if runtime == nil {
		return nil, nil, errors.New("missing security runtime")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := validatePeerPlaneConfig(cfg); err != nil {
		return nil, nil, err
	}
	if prepared != nil {
		if cfg.ListenAddress == "" || runtime.mode != "off" || cfg.Identity.AuthMode != runtime.mode ||
			prepared.timeLease == nil || !sameWorkloadIdentityConfig(prepared.config, cfg.Identity) {
			return nil, nil, errDataAuthorUnbound
		}
		if err := prepared.CheckWorkload(ctx); err != nil {
			return nil, nil, err
		}
		return prepared, nil, nil
	}
	if cfg.ListenAddress == "" {
		return NewConfiguredPeerIdentity(cfg)
	}
	if cfg.Identity.AuthMode != runtime.mode {
		return nil, nil, errors.New("data workload belongs to a different current cohort")
	}
	if runtime.mode == "oidc" {
		if runtime.current == nil {
			return nil, nil, errors.New("OIDC requires its owned quorum authority")
		}
		p := runtime.current.Profile()
		if cfg.Identity.AuthMode != "oidc" || cfg.Identity.CurrentProfile != p.Binding() || cfg.Identity.SecurityGeneration != p.Generation || cfg.Identity.WriterPublicKey != [32]byte{} {
			return nil, nil, errors.New("data workload belongs to a different current cohort")
		}
		return newPeerIdentityWithWorkloadTime(ctx, cfg, runtime.current.WorkloadTime())
	}
	return newOFFWorkloadPeerIdentity(ctx, cfg)
}

func sameWorkloadIdentityConfig(left, right PeerIdentityConfig) bool {
	left.Now, left.TimeBounds, left.Time = nil, nil, nil
	right.Now, right.TimeBounds, right.Time = nil, nil, nil
	return reflect.DeepEqual(left, right)
}

func newOFFWorkloadPeerIdentity(ctx context.Context, cfg PeerPlaneConfig) (*PeerIdentityRuntime, func(), error) {
	if err := validatePeerPlaneConfig(cfg); err != nil {
		return nil, nil, err
	}
	if cfg.ListenAddress == "" || cfg.Identity.AuthMode != "off" {
		return nil, nil, errDataAuthorUnbound
	}
	var lease *security.WorkloadTime
	if security.NativeWorkloadTimeTarget() {
		var err error
		lease, err = security.OpenWorkloadTime(ctx)
		if err != nil {
			return nil, nil, err
		}
	}
	return newPeerIdentityWithWorkloadTime(ctx, cfg, lease)
}

func newPeerIdentityWithWorkloadTime(ctx context.Context, cfg PeerPlaneConfig, lease *security.WorkloadTime) (*PeerIdentityRuntime, func(), error) {
	if lease != nil {
		cfg.Identity.Now, cfg.Identity.TimeBounds, cfg.Identity.Time = lease.VerificationTime, lease.TimeBounds, lease.Observe
	}
	peer, _, err := NewConfiguredPeerIdentity(cfg)
	if err != nil {
		return nil, nil, errors.Join(err, lease.Close())
	}
	peer.timeLease = lease
	if err = ctx.Err(); err != nil {
		return nil, nil, errors.Join(err, peer.Close())
	}
	return peer, func() { _ = peer.Close() }, nil
}
