package provider

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

var errDataAuthorUnbound = errors.New("data author custody has no live workload authority")

// ReadDataAuthorCustodyFile shares the strict checkpoint path contract across
// startup and stopped-node commands. An explicitly empty value is an error.
func ReadDataAuthorCustodyFile(reader *envconfig.Reader) (string, error) {
	path := envconfig.DataAuthorCustodyFile.Read(reader)
	if _, present := reader.LookupEnv(envconfig.DataAuthorCustodyFile.Key()); !present {
		return "", nil
	}
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("%s requires an absolute clean checkpoint file path", envconfig.DataAuthorCustodyFile.Key())
	}
	return path, nil
}

// This handoff keeps the runtime's original-admission callback closed until
// composition checks the actual local workload certificate and live cohort.
type dataAuthorStartup struct {
	peer atomic.Pointer[PeerIdentityRuntime]
	// A successful Graph constructor supplies these before any bind or use.
	domain [32]byte
	epoch  authorcustody.Epoch
}

func (a *dataAuthorStartup) authorize(ctx context.Context, epoch authorcustody.Epoch) error {
	if a == nil {
		return errDataAuthorUnbound
	}
	return checkDataAuthorLease(ctx, a.peer.Load(), a.domain, epoch)
}

// CertifyDataAuthorStartup validates the enrolled author with the same native
// peer lease used for service readiness. Certify it before acquiring any
// public or private listener.
func CertifyDataAuthorStartup(ctx context.Context, cfg CacheConfig, peer *PeerIdentityRuntime) error {
	if cfg.authorCustodyFile == "" {
		return nil
	}
	startup := cfg.authorStartup
	if startup == nil || startup.epoch.Number == 0 {
		return errDataAuthorUnbound
	}
	if err := checkDataAuthorLease(ctx, peer, startup.domain, startup.epoch); err != nil {
		return err
	}
	if !startup.peer.CompareAndSwap(nil, peer) {
		return errDataAuthorUnbound
	}
	return nil
}

func checkDataAuthorLease(ctx context.Context, peer *PeerIdentityRuntime, domain [32]byte, epoch authorcustody.Epoch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if peer == nil || peer.store == nil || peer.certificate.Leaf == nil || peer.config.Time == nil ||
		peer.store.Domain().Digest() != domain {
		return errDataAuthorUnbound
	}
	public, ok := peer.certificate.Leaf.PublicKey.(ed25519.PublicKey)
	if !ok || len(public) != ed25519.PublicKeySize || [ed25519.PublicKeySize]byte(public) != epoch.Binding.Key {
		return errDataAuthorUnbound
	}
	self, cohort, lower, upper, err := peer.store.CheckLocalTimeBounds(ctx)
	if err != nil {
		return err
	}
	if !epoch.ValidAt(lower, upper) {
		return errDataAuthorUnbound
	}
	binding, err := historycoverage.BindAuthor(cohort, self, epoch.Binding.Origin, public)
	if err != nil || cohort != epoch.Cohort || binding != epoch.Binding {
		return errDataAuthorUnbound
	}
	return nil
}

func openDataAuthor(ctx context.Context, db *graphstore.DB, cfg CacheConfig) (*dataruntime.AuthorCustodyRuntime, error) {
	marker, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return nil, err
	}
	if marker == ([32]byte{}) && cfg.authorCustodyFile == "" {
		return nil, nil
	}
	if marker == ([32]byte{}) || cfg.authorCustodyFile == "" || cfg.authorStartup == nil {
		return nil, errors.New("data author enrollment and independent custody configuration must both be present")
	}
	owner, err := authorcustody.OpenBound(cfg.authorCustodyFile, marker)
	if err != nil {
		return nil, err
	}
	state, err := owner.State()
	if err != nil {
		return nil, errors.Join(err, owner.Close())
	}
	if state.Identity.Origin != db.NodeID() {
		return nil, errors.Join(authorcustody.ErrConflict, owner.Close())
	}
	if state.Phase == authorcustody.Frozen {
		return nil, errors.Join(authorcustody.ErrFrozen, owner.Close())
	}
	if state.Phase != authorcustody.Active {
		return nil, errors.Join(authorcustody.ErrPending, owner.Close())
	}
	cfg.authorStartup.domain, cfg.authorStartup.epoch = state.Identity.Domain, state.Epoch
	return &dataruntime.AuthorCustodyRuntime{Owner: owner, Authorize: cfg.authorStartup.authorize}, nil
}

// ReadDataAuthorSigningKey loads the stopped workload's existing Ed25519
// key using the same private-file checks as its native peer listener.
func ReadDataAuthorSigningKey(path string) (ed25519.PrivateKey, error) {
	raw, err := readSecurityOperatorFile(path, true, 64<<10)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, authorcustody.ErrInvalid
	}
	defer clear(block.Bytes)
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, authorcustody.ErrInvalid
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, authorcustody.ErrInvalid
	}
	return key, nil
}

// ReadDataAuthorReceiptPolicy reads the same immutable epoch policy used at
// runtime. Author init itself initializes the selected empty ledger, so the
// resulting Receipt Graph will always use restart mode.
func ReadDataAuthorReceiptPolicy(reader *envconfig.Reader) (*mutationreceipt.Config, error) {
	receipt := loadReceiptConfig(reader)
	if len(reader.Findings()) != 0 {
		return nil, errors.New("invalid receipt configuration for data-author initialization")
	}
	if receipt.Mode == ReceiptModeGraphOnly {
		return nil, validateReceiptConfig(receipt, backup.Config{}, ReplicationConfig{})
	}
	if receipt.Mode != ReceiptModeRestart || receipt.MaxBytes <= 0 {
		return nil, errors.New("data-author initialization in receipt mode requires restart and a positive retained byte budget")
	}
	policy := receipt.receiptConfig(time.Time{})
	if _, err := mutationreceipt.New(policy); err != nil {
		return nil, err
	}
	return &policy, nil
}
