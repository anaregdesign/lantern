package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/security"
)

// PeerIdentityRuntime is staged trusted composition. It certifies one
// independently durable membership/certificate boundary; it does not certify
// current serving authority or enable the production listener by itself.
type PeerIdentityRuntime struct {
	config       PeerIdentityConfig
	store        *peerauth.Store
	certificate  tls.Certificate
	roots        *x509.CertPool
	timeLease    *security.WorkloadTime
	observations atomic.Pointer[peerObservations]
	closeOnce    sync.Once
	closeErr     error
}

func NewPeerIdentityRuntime(config PeerIdentityConfig) (*PeerIdentityRuntime, func(), error) {
	return newPeerIdentityRuntime(config, nil)
}

// A stopped transfer can borrow only the previously selected cohort. It does
// not advance the membership checkpoint while trying to acquire an artifact.
func newPeerIdentityRuntime(config PeerIdentityConfig, selected *peerauth.Cohort) (_ *PeerIdentityRuntime, cleanup func(), err error) {
	explicit := config.ExpectedDomain != (peerauth.Domain{})
	if explicit && (config.AuthMode != "oidc" || config.ExpectedOperatorKey == [32]byte{} || len(config.FixedMembers) < 1 || len(config.FixedMembers) > 31) ||
		!explicit && (config.ExpectedOperatorKey != [32]byte{} || len(config.FixedMembers) != 0) {
		return nil, nil, peerauth.ErrMembership
	}
	config.FixedMembers = slices.Clone(config.FixedMembers)
	if config.SelfIdentity == "" || config.StateMode != "fresh" && config.StateMode != "resume" ||
		config.CurrentProfile != "" && (config.TimeBounds == nil || config.Now == nil) {
		return nil, nil, peerauth.ErrMembership
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	ca, err := readSecurityOperatorFile(config.CAFile, false, 1<<20)
	if err != nil {
		return nil, nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, nil, peerauth.ErrMembership
	}
	key, err := loadOperatorPublicKey(config.OperatorKeyFile)
	if err != nil {
		return nil, nil, err
	}
	if explicit && !bytes.Equal(key, config.ExpectedOperatorKey[:]) {
		return nil, nil, peerauth.ErrMembership
	}
	raw, err := readSecurityOperatorFile(config.ManifestFile, false, peerauth.MaxManifestBytes)
	if err != nil {
		return nil, nil, err
	}
	domain := peerauth.Domain{Deployment: config.Deployment, NamespaceFormat: keyspace.Version, AuthMode: config.AuthMode, SecurityGeneration: config.SecurityGeneration, WriterPublicKey: config.WriterPublicKey, TrustDigest: sha256.Sum256(ca), CurrentProfile: config.CurrentProfile}
	if explicit && domain != config.ExpectedDomain {
		return nil, nil, peerauth.ErrMembership
	}
	manifest, err := peerauth.VerifyManifest(raw, key, domain)
	if err != nil {
		return nil, nil, err
	}
	if explicit && !slices.Equal(manifest.Members, config.FixedMembers) {
		return nil, nil, peerauth.ErrMembership
	}
	if selected != nil && (config.StateMode != "resume" || manifest.Cohort() != *selected) {
		return nil, nil, peerauth.ErrMembership
	}
	certPEM, err := readSecurityOperatorFile(config.CertFile, false, 64<<10)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err := readSecurityOperatorFile(config.KeyFile, true, 64<<10)
	if err != nil {
		return nil, nil, err
	}
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil || len(certificate.Certificate) == 0 {
		return nil, nil, peerauth.ErrMembership
	}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil || len(leaf.URIs) != 1 || leaf.URIs[0].String() != config.SelfIdentity {
		return nil, nil, peerauth.ErrMembership
	}
	certificate.Leaf = leaf
	var self peerauth.Member
	for _, member := range manifest.Members {
		if member.Identity == config.SelfIdentity {
			self = member
		}
	}
	if self == (peerauth.Member{}) || self.SPKI != sha256.Sum256(leaf.RawSubjectPublicKeyInfo) {
		return nil, nil, peerauth.ErrMembership
	}
	intermediates := x509.NewCertPool()
	for _, encoded := range certificate.Certificate[1:] {
		cert, err := x509.ParseCertificate(encoded)
		if err != nil {
			return nil, nil, peerauth.ErrMembership
		}
		intermediates.AddCert(cert)
	}
	low, high := time.Time{}, time.Time{}
	if config.Time != nil {
		observation, err := config.Time()
		if err != nil || observation == nil {
			return nil, nil, peerauth.ErrMembership
		}
		low, high = observation.Bounds()
	} else if config.TimeBounds != nil {
		low, high, err = config.TimeBounds()
		if err != nil {
			return nil, nil, err
		}
	} else {
		low = config.Now()
		high = low
	}
	if low.IsZero() || high.IsZero() || low.After(high) {
		return nil, nil, peerauth.ErrMembership
	}
	var selfCertificates []peerauth.CertificateWindow
	for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth} {
		chains, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: high, KeyUsages: []x509.ExtKeyUsage{usage}})
		if err != nil {
			return nil, nil, peerauth.ErrMembership
		}
		window, err := peerauth.SelectCertificateWindow(chains, leaf, low, high)
		if err != nil {
			return nil, nil, err
		}
		selfCertificates = append(selfCertificates, window)
	}

	origin, err := url.Parse(self.Origin)
	if err != nil || leaf.VerifyHostname(origin.Hostname()) != nil {
		return nil, nil, peerauth.ErrMembership
	}
	options := peerauth.StoreOptions{Path: config.StateFile, Key: key, Domain: domain, Self: self, Now: config.Now, TimeBounds: config.TimeBounds, Time: config.Time, SelfCertificates: selfCertificates}
	if config.AuthMode == "oidc" {
		options.FixedMembers = manifest.Members
		if explicit {
			options.FixedMembers = config.FixedMembers
		}
	}
	var store *peerauth.Store
	if config.StateMode == "fresh" {
		store, err = peerauth.CreateStore(options, raw)
	} else {
		store, err = peerauth.ResumeStore(options)
		if err == nil {
			if selected == nil {
				err = store.Apply(raw)
			} else if cohort, liveErr := store.LiveCohort(); liveErr != nil || cohort != *selected {
				err = errors.Join(peerauth.ErrMembership, liveErr)
			}
		}
	}
	if err != nil {
		if store != nil {
			err = errors.Join(err, store.Close())
		}
		return nil, nil, err
	}
	if _, _, err := store.Member(self.Identity); err != nil {
		return nil, nil, errors.Join(err, store.Close())
	}
	runtime := &PeerIdentityRuntime{config: config, store: store, certificate: certificate, roots: roots}
	if runtime.CheckWorkload(context.Background()) != nil {
		return nil, nil, errors.Join(peerauth.ErrMembership, store.Close())
	}
	return runtime, func() { _ = runtime.Close() }, nil
}

func (r *PeerIdentityRuntime) TLSConfig() *tls.Config {
	config := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{r.certificate},
		ClientCAs: r.roots.Clone(), ClientAuth: tls.RequireAndVerifyClientCert, NextProtos: []string{"h2", "http/1.1"},
		SessionTicketsDisabled: true, VerifyConnection: func(state tls.ConnectionState) error {
			_, err := r.store.Admit(&state, "")
			return err
		}}
	if r.config.TimeBounds != nil || r.config.Time != nil {
		config.Time = r.config.Now
	}
	return config
}

func (r *PeerIdentityRuntime) ProtectPeerHTTPHandler(next http.Handler, options ...connect.HandlerOption) http.Handler {
	return r.store.ProtectHandler(next, options...)
}

func (r *PeerIdentityRuntime) ReloadMembership() error {
	raw, err := readSecurityOperatorFile(r.config.ManifestFile, false, peerauth.MaxManifestBytes)
	if err != nil {
		return err
	}
	if observations := r.observations.Load(); observations != nil {
		return r.store.ApplyWithPeerObservation(raw, observations.reconcile)
	}
	return r.store.Apply(raw)
}

func (r *PeerIdentityRuntime) ApprovedOrigins() ([]string, error) { return r.store.Origins() }

// HTTPClient carries workload certificates only. It cannot inherit browser or
// machine credentials, environment proxies, redirects or plaintext fallback.
func (r *PeerIdentityRuntime) HTTPClient() *http.Client {
	return peerauth.NewHTTPClient(r.store, r.certificate, r.roots)
}

func (r *PeerIdentityRuntime) CheckWorkload(ctx context.Context) error {
	if r == nil || r.store == nil {
		return peerauth.ErrMembership
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, _, err := r.store.Member(r.config.SelfIdentity)
	return err
}

// Close is also App's error-returning cleanup after all peer users have joined.
func (r *PeerIdentityRuntime) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() { r.closeErr = errors.Join(r.store.Close(), r.timeLease.Close()) })
	return r.closeErr
}
