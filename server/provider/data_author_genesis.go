package provider

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

type genesisAuthorPlan struct {
	Member string `json:"member_id"`
	Origin string `json:"origin"`
	Key    string `json:"public_key"`
}

type genesisPlan struct {
	Domain  string                 `json:"domain_sha256"`
	Donor   string                 `json:"donor_member_id"`
	Format  string                 `json:"format"`
	Receipt *DataAuthorReceiptPlan `json:"receipt,omitempty"`
	Starts  time.Time              `json:"starts"`
	Ends    time.Time              `json:"ends"`
	Authors []genesisAuthorPlan    `json:"authors"`
}

func readGenesisPlan(path string) (genesisPlan, error) {
	raw, err := readSecurityOperatorFile(path, false, 64<<10)
	if err != nil {
		return genesisPlan{}, err
	}
	var plan genesisPlan
	if err := strictSecurityConfigJSON(string(raw), &plan); err != nil {
		return genesisPlan{}, errors.New("invalid genesis plan JSON")
	}
	return plan, nil
}

func decodeGenesisHex(raw string, target []byte) bool {
	if len(raw) != 2*len(target) {
		return false
	}
	_, err := hex.Decode(target, []byte(raw))
	if err != nil {
		return false
	}
	var any byte
	for _, b := range target {
		any |= b
	}
	return any != 0
}

func (plan genesisPlan) certificate(manifest peerauth.Manifest, roster []byte) (historycoverage.Certificate, historycoverage.ReceiptEpochPolicy, error) {
	invalid := errors.New("genesis plan differs from its signed workload roster or empty native profile")
	var domain [32]byte
	var policy historycoverage.ReceiptEpochPolicy
	var donor [16]byte
	if !decodeGenesisHex(plan.Domain, domain[:]) || domain != manifest.Domain.Digest() ||
		!decodeGenesisHex(plan.Donor, donor[:]) || len(plan.Authors) != len(manifest.Members) {
		return historycoverage.Certificate{}, policy, invalid
	}
	var format pb.SnapshotFormat
	switch plan.Format {
	case "graph-only":
		if plan.Receipt != nil {
			return historycoverage.Certificate{}, policy, invalid
		}
		format = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	case "receipt":
		config, err := plan.Receipt.config()
		if err != nil || config == nil {
			return historycoverage.Certificate{}, policy, invalid
		}
		policy, err = receiptPolicyPair(config)
		if err != nil {
			return historycoverage.Certificate{}, policy, err
		}
		format = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
	default:
		return historycoverage.Certificate{}, policy, invalid
	}
	starts, ends := plan.Starts.UnixNano(), plan.Ends.UnixNano()
	if plan.Starts.IsZero() || starts <= 0 || ends <= starts ||
		!time.Unix(0, starts).Equal(plan.Starts) || !time.Unix(0, ends).Equal(plan.Ends) ||
		plan.Starts.Before(manifest.IssuedAt) || !plan.Starts.Before(manifest.ExpiresAt.Add(-peerauth.ClockMargin)) {
		return historycoverage.Certificate{}, policy, invalid
	}
	certificate := historycoverage.Certificate{Domain: domain, Epoch: 1, ActiveRoster: historycoverage.RosterDigest(roster),
		Starts: starts, Ends: ends, Donor: donor}
	var donorOrigin hlc.NodeID
	for _, entry := range plan.Authors {
		var memberID [16]byte
		var origin hlc.NodeID
		var key [ed25519.PublicKeySize]byte
		if !decodeGenesisHex(entry.Member, memberID[:]) || !decodeGenesisHex(entry.Origin, origin[:]) || !decodeGenesisHex(entry.Key, key[:]) {
			return historycoverage.Certificate{}, policy, invalid
		}
		i := slices.IndexFunc(manifest.Members, func(member peerauth.Member) bool { return member.ID == memberID })
		if i < 0 {
			return historycoverage.Certificate{}, policy, invalid
		}
		binding, err := historycoverage.BindAuthor(manifest.Cohort(), manifest.Members[i], origin, key[:])
		if err != nil {
			return historycoverage.Certificate{}, policy, err
		}
		certificate.Authors = append(certificate.Authors, historycoverage.Author{Binding: binding, FirstSeq: 1})
		if memberID == donor {
			donorOrigin = origin
		}
	}
	slices.SortFunc(certificate.Authors, func(a, b historycoverage.Author) int {
		return bytes.Compare(a.Binding.Member[:], b.Binding.Member[:])
	})
	cut, err := historycoverage.EmptyGenesisCut(format, donorOrigin, policy)
	if err != nil {
		return historycoverage.Certificate{}, policy, err
	}
	certificate.Cut = cut
	return certificate, policy, nil
}

// ProposeDataAuthorGenesis uses only the stopped donor's own TLS workload
// key and proves the exact initialized local Graph and Receipt profile.
func ProposeDataAuthorGenesis(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, peer PeerPlaneConfig,
	planPath, rosterPath string) ([]byte, error) {
	if err := validatePeerPlaneConfig(peer); err != nil || peer.ListenAddress == "" {
		return nil, errDataAuthorUnbound
	}
	domain, operator, err := configuredAuthorTrust(peer.Identity)
	if err != nil {
		return nil, err
	}
	plan, err := readGenesisPlan(planPath)
	if err != nil {
		return nil, err
	}
	roster, err := readSecurityOperatorFile(rosterPath, false, peerauth.MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	manifest, err := peerauth.VerifyManifest(roster, operator, domain)
	if err != nil || len(peer.Identity.FixedMembers) != 0 && !slices.Equal(manifest.Members, peer.Identity.FixedMembers) {
		return nil, errDataAuthorUnbound
	}
	certificate, policy, err := plan.certificate(manifest, roster)
	if err != nil {
		return nil, err
	}
	state, err := owner.State()
	if err != nil {
		return nil, err
	}
	member := slices.IndexFunc(manifest.Members, func(member peerauth.Member) bool { return member.Identity == peer.Identity.SelfIdentity })
	if member < 0 || manifest.Members[member].ID != state.Identity.Member || certificate.Donor != state.Identity.Member ||
		certificate.Domain != state.Identity.Domain || certificate.Cut.HLC.NodeID != state.Identity.Origin {
		return nil, authorcustody.ErrConflict
	}
	format, actualPolicy, err := dataruntime.ReadAuthorGenesisProfile(ctx, db, owner, keyspace.Version)
	if err != nil {
		return nil, err
	}
	if format != certificate.Cut.Format || actualPolicy != policy {
		return nil, authorcustody.ErrConflict
	}
	key, err := ReadDataAuthorSigningKey(peer.Identity.KeyFile)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	if !bytes.Equal(key.Public().(ed25519.PublicKey), state.Identity.Key[:]) {
		return nil, authorcustody.ErrConflict
	}
	message, err := certificate.DonorSigningMessage()
	if err != nil {
		return nil, err
	}
	copy(certificate.DonorSignature[:], ed25519.Sign(key, message))
	return certificate.MarshalBinary()
}

// SignDataAuthorGenesis checks the donor proposal against an independently
// reviewed plan. This offline command needs no serving environment or
// workload private key.
func SignDataAuthorGenesis(planPath, rosterPath, proposalPath, operatorPath, issuanceDirectory string) ([]byte, error) {
	key, err := ReadDataAuthorSigningKey(operatorPath)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return SignDataAuthorGenesisWithKey(planPath, rosterPath, proposalPath, issuanceDirectory, key)
}

// SignDataAuthorGenesisWithKey uses an operator key already held in offline
// custody. It enforces the same durable Receipt issuance as the file-key CLI.
func SignDataAuthorGenesisWithKey(planPath, rosterPath, proposalPath, issuanceDirectory string, key ed25519.PrivateKey) ([]byte, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, authorcustody.ErrInvalid
	}
	plan, err := readGenesisPlan(planPath)
	if err != nil {
		return nil, err
	}
	roster, err := readSecurityOperatorFile(rosterPath, false, peerauth.MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	var untrusted struct {
		Payload struct {
			Domain peerauth.Domain `json:"domain"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(roster, &untrusted); err != nil {
		return nil, peerauth.ErrMembership
	}
	var expectedDomain [32]byte
	if !decodeGenesisHex(plan.Domain, expectedDomain[:]) || expectedDomain != untrusted.Payload.Domain.Digest() {
		return nil, errDataAuthorUnbound
	}
	manifest, err := peerauth.VerifyManifest(roster, key.Public().(ed25519.PublicKey), untrusted.Payload.Domain)
	if err != nil {
		return nil, err
	}
	expected, policy, err := plan.certificate(manifest, roster)
	if err != nil {
		return nil, err
	}
	proposal, err := readSecurityOperatorFile(proposalPath, false, int64(historycoverage.MaxCertificateBytes))
	if err != nil {
		return nil, err
	}
	var claim func() error
	if policy != (historycoverage.ReceiptEpochPolicy{}) {
		record, err := newReceiptEpochIssuance(expected.Domain, key, plan, historycoverage.ReceiptEpochHandoff{Successor: policy})
		if err != nil {
			return nil, err
		}
		claim = func() error { return record.claimGenesis(issuanceDirectory, proposal) }
	}
	return historycoverage.SignGenesisProposal(proposal, expected, manifest.Domain, roster, key, policy, claim)
}
