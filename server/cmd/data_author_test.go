package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/provider"
)

func TestDataAuthorInitCreatesOnlyMarkedPendingGraph(t *testing.T) {
	root := t.TempDir()
	target, custodyFile := filepath.Join(root, "graph"), filepath.Join(root, "author")
	var seed [ed25519.SeedSize]byte
	seed[0] = 9
	public := ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey)
	domain, member := [32]byte{1}, [16]byte{2}
	args := []string{"init", "--json", "--target", target, "--domain-sha256", hex.EncodeToString(domain[:]),
		"--member-id", hex.EncodeToString(member[:]), "--public-key", hex.EncodeToString(public)}
	environment := []string{envconfig.DataAuthorCustodyFile.Key() + "=" + custodyFile}
	ctx := t.Context()
	var out bytes.Buffer
	if err := initGraphStore(ctx, []string{"--target", target}, &out, environment); err == nil {
		t.Fatal("ordinary Graph initialization accepted configured author custody")
	}
	if err := dataAuthor(ctx, args, &out, environment); err != nil {
		t.Fatal(err)
	}
	var initialized struct {
		Origin string `json:"origin"`
	}
	if err := json.Unmarshal(out.Bytes(), &initialized); err != nil {
		t.Fatal("invalid initialized Origin JSON", err)
	}
	if err := dataAuthor(ctx, args, &out, environment); err == nil {
		t.Fatal("created over an existing enrolled Graph")
	}
	db, err := graphstore.OpenExisting(ctx, target, hlc.NodeID{})
	if err != nil {
		t.Fatal(err)
	}
	identity := authorcustody.Identity{Domain: domain, Member: member, Origin: db.NodeID(), Key: [32]byte(public)}
	if want := hex.EncodeToString(identity.Origin[:]); initialized.Origin != want {
		t.Fatalf("initialized Origin = %q, want %q", initialized.Origin, want)
	}
	marker, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil || marker != identity.Digest() {
		t.Fatalf("expected exact native marker, got %x/%v", marker, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := dataAuthor(ctx, []string{"status", "--target", target}, &out, environment); err != nil ||
		!strings.Contains(out.String(), "phase unenrolled") {
		t.Fatalf("pending enrolled status: %q, %v", out.String(), err)
	}
	if err := dataAuthor(ctx, []string{"status", "--target", target}, &out, nil); err == nil {
		t.Fatal("opened marked Graph without custody configuration")
	}
	out.Reset()
	if err := dataAuthor(ctx, []string{"status", "--target", target, "--json"}, &out, environment); err != nil {
		t.Fatal(err)
	}
	var status dataAuthorStatus
	if err := json.Unmarshal(out.Bytes(), &status); err != nil || status.Format != "graph-only" ||
		status.Origin != initialized.Origin || status.Phase != authorcustody.Unenrolled ||
		status.ReceiptEpoch != "" || status.ReceiptPolicySHA256 != "" {
		t.Fatal("stopped GraphOnly status differs from the initialized cut", status, err)
	}

	cfg, err := provider.NewConfig([]string{"LANTERN_DATA_DIR=" + target, "LANTERN_BACKUP_RESTORE_ON_START=false"})
	if err != nil {
		t.Fatal(err)
	}
	if _, closeRuntime, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil); err == nil {
		closeRuntime()
		t.Fatal("marked Graph opened through ordinary production startup without custody")
	}
}

func TestDataAuthorStatusJSONReadsNativeReceiptEpochAndPolicy(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "graph")
	custody := filepath.Join(root, "custody.json")
	identity := authorcustody.Identity{Domain: [32]byte{1}, Member: [16]byte{2}, Key: [32]byte{3}}
	receipt := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{4}, Retention: 90 * time.Minute, MaxEntries: 7, MaxBytes: 1 << 20,
		ClockHighWater: time.Unix(1000, 0),
	}
	policy, err := mutationreceipt.New(receipt)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := backup.InitializeAuthorGraphStore(t.Context(), target, tarpstorage.Budgets{}, custody, identity, &receipt)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	env := []string{envconfig.DataAuthorCustodyFile.Key() + "=" + custody}
	if err := dataAuthor(t.Context(), []string{"status", "--target", target, "--json"}, &output, env); err != nil {
		t.Fatal(err)
	}
	var status dataAuthorStatus
	if err := json.Unmarshal(output.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	expectedPolicy := policy.PolicyFingerprint()
	if status.Origin != hex.EncodeToString(origin[:]) || status.Domain != hex.EncodeToString(identity.Domain[:]) ||
		status.Member != hex.EncodeToString(identity.Member[:]) || status.PublicKey != hex.EncodeToString(identity.Key[:]) ||
		status.Phase != authorcustody.Unenrolled || status.Epoch != 0 || status.Pending || status.Format != "receipt" ||
		status.ReceiptEpoch != hex.EncodeToString(receipt.Epoch[:]) || status.ReceiptPolicySHA256 != hex.EncodeToString(expectedPolicy[:]) {
		t.Fatalf("status did not report the stored receipt policy and enrollment: %+v", status)
	}
}
