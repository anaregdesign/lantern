package provider

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

// DataAuthorReceiptPlan is the exact, human-reviewed Receipt configuration.
// The fingerprint is always computed from these values with the native codec.
type DataAuthorReceiptPlan struct {
	Epoch      string `json:"epoch"`
	Retention  string `json:"retention"`
	MaxEntries int    `json:"max_entries"`
	MaxBytes   int    `json:"max_bytes"`
}

func (p *DataAuthorReceiptPlan) config() (*mutationreceipt.Config, error) {
	if p == nil {
		return nil, nil
	}
	if p.MaxBytes <= 0 {
		return nil, mutationreceipt.ErrInvalidConfig
	}
	config := &mutationreceipt.Config{MaxEntries: p.MaxEntries, MaxBytes: uint64(p.MaxBytes)}
	retention, err := time.ParseDuration(p.Retention)
	if err != nil || !decodeGenesisHex(p.Epoch, config.Epoch[:]) {
		return nil, mutationreceipt.ErrInvalidConfig
	}
	config.Retention = retention
	if _, err := receiptPolicyPair(config); err != nil {
		return nil, err
	}
	return config, nil
}

func receiptPolicyPair(config *mutationreceipt.Config) (historycoverage.ReceiptEpochPolicy, error) {
	if config == nil {
		return historycoverage.ReceiptEpochPolicy{}, nil
	}
	store, err := mutationreceipt.New(*config)
	if err != nil {
		return historycoverage.ReceiptEpochPolicy{}, err
	}
	return historycoverage.ReceiptEpochPolicy{Epoch: config.Epoch, Fingerprint: store.PolicyFingerprint()}, nil
}

type receiptEpochIssuance struct {
	Domain      [32]byte                           `json:"domain"`
	Operator    [ed25519.PublicKeySize]byte        `json:"operator"`
	Plan        [sha256.Size]byte                  `json:"plan"`
	Predecessor historycoverage.ReceiptEpochPolicy `json:"predecessor"`
	Active      historycoverage.ReceiptEpochPolicy `json:"active"`
}

// ReserveDataAuthorReceiptEpoch records a reviewed rotation before predecessor
// fences or donor artifact preparation. Abandoned reservations are permanent.
func ReserveDataAuthorReceiptEpoch(planPath, operatorPath, directory string) error {
	plan, err := readAuthorSuccessorPlan(planPath)
	if err != nil {
		return err
	}
	transition, err := plan.transition()
	if err != nil || !transition.ReceiptHandoff.IsRotation() {
		return errors.Join(authorcustody.ErrInvalid, err)
	}
	operator, err := ReadDataAuthorSigningKey(operatorPath)
	if err != nil {
		return err
	}
	defer clear(operator)
	record, err := newReceiptEpochIssuance(transition.Domain, operator, plan, transition.ReceiptHandoff)
	if err != nil {
		return err
	}
	if err := record.checkPredecessor(directory); err != nil {
		return err
	}
	return writeReceiptIssuanceRecord(directory, receiptEpochRecordName(record.Active.Epoch), record, false)
}

func newReceiptEpochIssuance(domain [32]byte, operator ed25519.PrivateKey, plan any, pairs historycoverage.ReceiptEpochHandoff) (receiptEpochIssuance, error) {
	raw, err := json.Marshal(plan)
	if err != nil {
		return receiptEpochIssuance{}, err
	}
	return receiptEpochIssuance{Domain: domain, Operator: [32]byte(operator.Public().(ed25519.PublicKey)), Plan: sha256.Sum256(raw),
		Predecessor: pairs.Predecessor, Active: pairs.Successor}, nil
}

func (r receiptEpochIssuance) checkPredecessor(directory string) error {
	genesis, err := readReceiptIssuanceRecord(directory, "genesis.json")
	if err != nil {
		return err
	}
	if genesis.Domain != r.Domain || genesis.Operator != r.Operator || genesis.Active.Epoch == r.Active.Epoch {
		return authorcustody.ErrConflict
	}
	previous := genesis
	if previous.Active.Epoch != r.Predecessor.Epoch {
		previous, err = readReceiptIssuanceRecord(directory, receiptEpochRecordName(r.Predecessor.Epoch))
		if err != nil {
			return err
		}
	}
	if previous.Domain != r.Domain || previous.Operator != r.Operator || previous.Active != r.Predecessor {
		return authorcustody.ErrConflict
	}
	return checkReceiptIssuanceClaim(directory, r.Predecessor.Epoch)
}

func (r receiptEpochIssuance) claimGenesis(directory string, proposed []byte) error {
	if err := writeReceiptIssuanceRecord(directory, "genesis.json", r, true); err != nil {
		return err
	}
	return claimReceiptIssuance(directory, r.Active.Epoch, proposed)
}

func (r receiptEpochIssuance) claimSuccessor(directory string, proposed []byte) error {
	if err := r.checkPredecessor(directory); err != nil {
		return err
	}
	reserved, err := readReceiptIssuanceRecord(directory, receiptEpochRecordName(r.Active.Epoch))
	if err != nil {
		return err
	}
	if reserved != r {
		return authorcustody.ErrConflict
	}
	return claimReceiptIssuance(directory, r.Active.Epoch, proposed)
}

func receiptEpochRecordName(epoch [16]byte) string { return hex.EncodeToString(epoch[:]) + ".json" }
func receiptEpochClaimName(epoch [16]byte) string  { return hex.EncodeToString(epoch[:]) + ".claim" }

func checkReceiptIssuanceDirectory(path string) error {
	if err := checkPrivateReceiptOperatorDirectory(path); err != nil {
		return err
	}
	// Ensure even a newly created custody directory has a durable parent entry.
	return privatefile.SyncDirectory(filepath.Dir(path))
}

func checkPrivateReceiptOperatorDirectory(path string) error {
	if !cleanAbsolutePath(path) {
		return authorcustody.ErrInvalid
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("Receipt epoch operation requires an existing private operator directory")
	}
	return nil
}

func readReceiptIssuanceRecord(directory, name string) (receiptEpochIssuance, error) {
	var record receiptEpochIssuance
	if err := checkReceiptIssuanceDirectory(directory); err != nil {
		return record, err
	}
	raw, err := readSecurityOperatorFile(filepath.Join(directory, name), true, 4096)
	if err != nil {
		return record, err
	}
	if err := strictSecurityConfigJSON(string(raw), &record); err != nil {
		return record, err
	}
	return record, nil
}

func writeReceiptIssuanceRecord(directory, name string, record receiptEpochIssuance, exactRetry bool) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return writeReceiptIssuanceFile(directory, name, raw, exactRetry)
}

func checkReceiptIssuanceClaim(directory string, epoch [16]byte) error {
	raw, err := readSecurityOperatorFile(filepath.Join(directory, receiptEpochClaimName(epoch)), true, sha256.Size)
	if err != nil || len(raw) != sha256.Size {
		return errors.Join(authorcustody.ErrConflict, err)
	}
	return nil
}

func claimReceiptIssuance(directory string, epoch [16]byte, proposed []byte) error {
	digest := sha256.Sum256(proposed)
	return writeReceiptIssuanceFile(directory, receiptEpochClaimName(epoch), digest[:], true)
}

func writeReceiptIssuanceFile(directory, name string, raw []byte, exactRetry bool) error {
	if err := checkReceiptIssuanceDirectory(directory); err != nil {
		return err
	}
	file, err := privatefile.CreateTemp(directory, ".receipt-issuance-")
	if err != nil {
		return err
	}
	defer file.Close()
	defer os.Remove(file.Name())
	if n, err := file.Write(raw); err != nil || n != len(raw) {
		return errors.Join(io.ErrShortWrite, err)
	}
	if err := file.Sync(); err != nil {
		return err
	}
	path := filepath.Join(directory, name)
	if err := os.Link(file.Name(), path); err != nil {
		if !errors.Is(err, os.ErrExist) || !exactRetry {
			return err
		}
		existing, err := readSecurityOperatorFile(path, true, int64(len(raw)))
		if err != nil || !bytes.Equal(existing, raw) {
			return errors.Join(authorcustody.ErrConflict, err)
		}
	}
	return privatefile.SyncDirectory(directory)
}
