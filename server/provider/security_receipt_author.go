package provider

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/decisiontrace"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/config"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

type securityReceiptAuthor struct {
	target, custody string
	budgets         tarpstorage.Budgets
	policy          mutationreceipt.Config
	identity        authorcustody.Identity
}

// InitializeSecurityWithDataAuthor explicitly prepares the stopped Receipt Graph
// and its author custody with the same qualified clock as security initialization.
// The author remains unenrolled until an independently signed genesis is selected.
func InitializeSecurityWithDataAuthor(ctx context.Context, cfg SecurityConfig) (decisiontrace.AcquisitionCounts, error) {
	author, err := prepareSecurityReceiptAuthor(cfg)
	if err != nil {
		return decisiontrace.AcquisitionCounts{}, err
	}
	return initializeSecurity(ctx, cfg, &author)
}

func prepareSecurityReceiptAuthor(cfg SecurityConfig) (securityReceiptAuthor, error) {
	var author securityReceiptAuthor
	if cfg.Mode != "oidc" || cfg.ProvisionedPeer == nil || cfg.environment == nil {
		return author, errors.New("init-security --data-author requires provisioned OIDC peer trust")
	}
	reader := cfg.environment
	peer, err := loadPeerPlaneInputs(reader, cfg, loadPeerConfig(reader))
	if err != nil {
		return author, err
	}
	replication := loadReplicationConfig(reader, peer)
	receipts := loadReceiptConfig(reader)
	backups := loadBackupConfig(reader)
	if receipts.Mode != ReceiptModeRestart || !replication.nativePeerPlane || replication.nodeIDExplicit || backups.RestoreRequired {
		return author, errors.New("init-security --data-author requires Receipt restart mode, a new native Origin and no required restore")
	}
	if err := validateReceiptConfig(receipts, backups, replication); err != nil {
		return author, err
	}
	for _, setting := range []string{envconfig.DataAuthorGenesisCertificateFile.Key(), envconfig.DataAuthorGenesisRosterFile.Key()} {
		if _, set := reader.LookupEnv(setting); set {
			return author, errors.New("init-security --data-author requires stopped preparation before signed genesis selection")
		}
	}
	author.target = envconfig.DataDir.Read(reader)
	author.custody, err = ReadDataAuthorCustodyFile(reader)
	if err != nil {
		return author, err
	}
	if !cleanAbsolutePath(author.target) || !cleanAbsolutePath(author.custody) {
		return author, errors.New("init-security --data-author requires absolute Graph and independent author custody paths")
	}
	if err := authorcustody.CheckLocation(author.custody, author.target, author.target+".search", backups.Dir, cfg.PersistenceRoot, cfg.MaterialRoot); err != nil {
		return author, err
	}
	for _, path := range []string{author.target, author.custody, peer.Identity.StateFile} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				err = os.ErrExist
			}
			return author, fmt.Errorf("init-security --data-author requires a new target %q: %w", path, err)
		}
	}

	author.budgets = config.ReadGraphTarpBudgets(reader)
	if findings := reader.Findings(); len(findings) != 0 {
		return author, fmt.Errorf("%s: %s", findings[0].Key, findings[0].Reason)
	}
	if _, err := author.budgets.GraphOptions(); err != nil {
		return author, err
	}
	author.policy = receipts.receiptConfig(time.Time{})

	enrollment, err := ReadDataAuthorEnrollment(peer)
	if err != nil {
		return author, err
	}
	for _, field := range []struct {
		raw string
		dst []byte
	}{
		{enrollment.DomainSHA256, author.identity.Domain[:]},
		{enrollment.MemberID, author.identity.Member[:]},
		{enrollment.PublicKey, author.identity.Key[:]},
	} {
		if n, err := hex.Decode(field.dst, []byte(field.raw)); err != nil || n != len(field.dst) {
			return author, errDataAuthorUnbound
		}
	}
	key, err := ReadDataAuthorSigningKey(peer.Identity.KeyFile)
	if err != nil {
		return author, err
	}
	defer clear(key)
	if !slices.Equal(key.Public().(ed25519.PublicKey), author.identity.Key[:]) {
		return author, errDataAuthorUnbound
	}
	return author, nil
}

func (a *securityReceiptAuthor) initialize(ctx context.Context, peer *PeerIdentityRuntime) error {
	if peer == nil || peer.store == nil || peer.certificate.Leaf == nil || peer.config.Time == nil ||
		peer.store.Domain().Digest() != a.identity.Domain {
		return errDataAuthorUnbound
	}
	public, ok := peer.certificate.Leaf.PublicKey.(ed25519.PublicKey)
	if !ok || !slices.Equal(public, a.identity.Key[:]) {
		return errDataAuthorUnbound
	}
	member, _, lower, upper, err := peer.store.CheckLocalTimeBounds(ctx)
	if err != nil {
		return err
	}
	if member.ID != a.identity.Member || lower.IsZero() || upper.IsZero() || lower.After(upper) {
		return errDataAuthorUnbound
	}
	policy := a.policy
	policy.ClockHighWater = upper
	_, err = backup.InitializeAuthorGraphStore(ctx, a.target, a.budgets, a.custody, a.identity, &policy)
	return err
}
