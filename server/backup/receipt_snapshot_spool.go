package backup

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"

	"github.com/anaregdesign/lantern/core/privatefile"
)

type receiptSnapshotSpoolRole string

const (
	receiptSnapshotCanonical      receiptSnapshotSpoolRole = ".lantern-receipt-receive-"
	receiptSnapshotCountedOrigins receiptSnapshotSpoolRole = ".lantern-receipt-receive-origins-"
)

func openNativeReceiptSnapshotSpool(directory string, role receiptSnapshotSpoolRole) (*os.File, error) {
	return privatefile.OpenUnlinkedOnVolume(directory, createReceiptSnapshotSpoolSibling(role))
}

func createReceiptSnapshotSpoolSibling(role receiptSnapshotSpoolRole) func(parent, base string) (*os.File, error) {
	return func(parent, base string) (*os.File, error) {
		return privatefile.Create(filepath.Join(parent, receiptSnapshotSpoolSibling(base, role)), os.O_RDWR)
	}
}

func receiptSnapshotSpoolSibling(base string, role receiptSnapshotSpoolRole) string {
	digest := sha256.Sum256([]byte(base))
	return fmt.Sprintf("%s%x", role, digest[:16])
}
