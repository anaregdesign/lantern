package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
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

	cfg, err := provider.NewConfig([]string{"LANTERN_DATA_DIR=" + target, "LANTERN_BACKUP_RESTORE_ON_START=false"})
	if err != nil {
		t.Fatal(err)
	}
	if _, closeRuntime, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil); err == nil {
		closeRuntime()
		t.Fatal("marked Graph opened through ordinary production startup without custody")
	}
}
