package provider

import (
	"context"
	"errors"
	"io"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/security"
	"github.com/anaregdesign/lantern/server/replication"
)

// InstallPeerDataAuthorSuccessor obtains the exact approved donor artifact
// under independently selected workload membership before native selection.
func InstallPeerDataAuthorSuccessor(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, cfg *Config,
	certificatePath, rosterPath string, priorFiles DataAuthorSuccessorPriorFiles,
) error {
	return installDataAuthorSuccessor(ctx, db, owner, cfg, certificatePath, rosterPath, priorFiles,
		func(ctx context.Context, approved *historycoverage.Verified, limits dataruntime.AuthorSnapshotArtifactLimits,
			lease *security.WorkloadTime, install func(context.Context, *dataruntime.AuthorSnapshotArtifactReader, func(context.Context) error) error,
		) (result error) {
			identity := cfg.PeerPlane.Identity
			identity.StateMode = "resume"
			identity.Now, identity.TimeBounds, identity.Time = lease.VerificationTime, lease.TimeBounds, lease.Observe
			selected := approved.ActiveCohort()
			peer, _, err := newPeerIdentityRuntime(identity, &selected)
			if err != nil {
				return err
			}
			defer func() { result = errors.Join(result, peer.Close()) }()
			self, cohort, lower, upper, err := peer.store.CheckLocalTimeBounds(ctx)
			if err != nil || cohort != approved.ActiveCohort() || !approved.ValidAt(lower, upper) {
				return errors.Join(errDataAuthorUnbound, err)
			}
			if _, ok := approved.Member(self); !ok || self == approved.Donor() {
				return errDataAuthorUnbound
			}
			client := peer.HTTPClient()
			defer client.CloseIdleConnections()
			transport, err := replication.NewVerifiedPeerTransport(client, func(origin string) bool {
				member, _, err := peer.store.MemberAtOrigin(origin)
				return err == nil && member == approved.Donor()
			})
			if err != nil {
				return err
			}
			fetcher, err := replication.NewAuthorSnapshotArtifactFetcher(transport, int64(limits.MaxBytes))
			if err != nil {
				return err
			}
			return fetcher.Fetch(ctx, approved, func(ctx context.Context, input io.Reader) error {
				stream, err := dataruntime.NewAuthorSnapshotArtifactReader(ctx, input, limits)
				if err != nil {
					return err
				}
				return install(ctx, stream, replication.CheckAuthorSnapshotArtifactAdmission)
			})
		})
}
