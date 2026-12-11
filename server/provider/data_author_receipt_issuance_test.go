package provider

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

func TestStoppedReceiptEpochIssuance(t *testing.T) {
	_, operator, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clear(operator) })
	key, err := x509.MarshalPKCS8PrivateKey(operator)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	operatorPath := filepath.Join(directory, "operator.key")
	if err := os.WriteFile(operatorPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		t.Fatal(err)
	}
	clear(key)
	issuance := filepath.Join(directory, "issuance")
	if err := os.Mkdir(issuance, 0700); err != nil {
		t.Fatal(err)
	}
	domain := [32]byte{1}
	first := &DataAuthorReceiptPlan{Epoch: fmt.Sprintf("%x", [16]byte{1}), Retention: "1h", MaxEntries: 10, MaxBytes: 1 << 20}
	genesis, err := newReceiptEpochIssuance(domain, operator, genesisPlan{Receipt: first},
		historycoverage.ReceiptEpochHandoff{Successor: testAuthorReceiptPolicy(t, first)})
	if err != nil {
		t.Fatal(err)
	}
	publishGenesis := func(proposal string) error { return genesis.claimGenesis(issuance, []byte(proposal)) }
	if err := publishGenesis("exact genesis"); err != nil {
		t.Fatal(err)
	}
	if err := publishGenesis("exact genesis"); err != nil {
		t.Fatal(err)
	}
	if err := publishGenesis("different genesis"); !errors.Is(err, authorcustody.ErrConflict) {
		t.Fatalf("second genesis evidence was accepted: %v", err)
	}

	starts := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	second := &DataAuthorReceiptPlan{Epoch: fmt.Sprintf("%x", [16]byte{2}), Retention: "2h", MaxEntries: 20, MaxBytes: 2 << 20}
	plan := successorAuthorPlan{PreviousReceipt: first, PreviousEpoch: 1, Epoch: 2,
		PreviousCertificate: fmt.Sprintf("%x", [32]byte{2}), PreviousRoster: fmt.Sprintf("%x", [32]byte{3}),
		ActiveRoster: fmt.Sprintf("%x", [32]byte{4}), genesisPlan: genesisPlan{Format: "receipt",
			Domain: fmt.Sprintf("%x", domain), Donor: fmt.Sprintf("%x", [16]byte{1}), Starts: starts, Ends: starts.Add(time.Hour), Receipt: second}}
	planPath := filepath.Join(directory, "plan.json")
	writePlan := func(plan successorAuthorPlan) {
		t.Helper()
		raw, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(planPath, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writePlan(plan)
	current, _, handoff, err := plan.receiptPolicies()
	if err != nil || handoff.Predecessor != genesis.Active || handoff.Successor != testAuthorReceiptPolicy(t, second) {
		t.Fatal(handoff, err)
	}
	if _, err := ReadDataAuthorFenceTransition(planPath, current); err != nil {
		t.Fatal(err)
	}
	mismatched := *current
	mismatched.MaxEntries++
	if _, err := ReadDataAuthorFenceTransition(planPath, &mismatched); !errors.Is(err, authorcustody.ErrConflict) {
		t.Fatalf("changed configured predecessor caps were accepted: %v", err)
	}
	reserve := func() error { return ReserveDataAuthorReceiptEpoch(planPath, operatorPath, issuance) }
	next, err := newReceiptEpochIssuance(domain, operator, plan, handoff)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.claimSuccessor(issuance, []byte("exact successor")); err == nil {
		t.Fatal("unreserved successor could sign")
	}
	var contenders sync.WaitGroup
	results := make(chan error, 2)
	for range cap(results) {
		contenders.Go(func() { results <- reserve() })
	}
	contenders.Wait()
	close(results)
	var reserved int
	for err := range results {
		if err == nil {
			reserved++
		} else if !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
	}
	if reserved != 1 {
		t.Fatalf("successful reservations = %d, want 1", reserved)
	}
	changedPlan := plan
	changedPlan.Ends = changedPlan.Ends.Add(time.Minute)
	writePlan(changedPlan)
	if err := reserve(); !errors.Is(err, os.ErrExist) {
		t.Fatalf("an abandoned reservation could be reissued: %v", err)
	}
	changed, err := newReceiptEpochIssuance(domain, operator, changedPlan, handoff)
	if err != nil {
		t.Fatal(err)
	}
	if err := changed.claimSuccessor(issuance, []byte("different reviewed plan")); !errors.Is(err, authorcustody.ErrConflict) {
		t.Fatalf("a different reviewed plan could sign: %v", err)
	}
	if err := next.claimSuccessor(issuance, []byte("exact successor")); err != nil {
		t.Fatal(err)
	}
	if err := next.claimSuccessor(issuance, []byte("exact successor")); err != nil {
		t.Fatal(err)
	}
	if err := next.claimSuccessor(issuance, []byte("other successor")); !errors.Is(err, authorcustody.ErrConflict) {
		t.Fatalf("a second candidate for the same epoch could sign: %v", err)
	}

	plan.Receipt, plan.PreviousReceipt = first, second
	plan.PreviousEpoch, plan.Epoch = 2, 3
	writePlan(plan)
	if err := reserve(); !errors.Is(err, authorcustody.ErrConflict) {
		t.Fatalf("genesis epoch was reusable: %v", err)
	}
}

func testAuthorReceiptPolicy(t *testing.T, plan *DataAuthorReceiptPlan) historycoverage.ReceiptEpochPolicy {
	t.Helper()
	config, err := plan.config()
	if err != nil {
		t.Fatal(err)
	}
	pair, err := receiptPolicyPair(config)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}
