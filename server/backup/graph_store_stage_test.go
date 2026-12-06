package backup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/lantern/core/storage/scratch"
)

func TestGraphBackupStageNativeRetryRequiresClearedAttempt(t *testing.T) {
	const imageBytes = 48 << 10
	stage := graphBackupStage{path: t.TempDir(), budget: scratch.NewVolumeBudget(1 << 20)}
	if err := stage.pin(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage.root.Close() }()
	defer func() { stage.lease.Release() }()
	inner := filepath.Join(stage.path, "inner-attempt")
	acquire := func(bytes uint64) (func(), error) {
		t.Helper()
		dir, err := os.Open(inner)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dir.Close() }()
		raw, err := dir.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		return stage.acquireImage(t.Context(), raw, bytes)
	}
	if err := os.Mkdir(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	finish, err := acquire(imageBytes)
	if err != nil {
		t.Fatal(err)
	}
	first := stage.budget.Observe()
	if first.AccountedBytes == 0 {
		t.Fatal("no destination charge")
	}
	if err := os.Remove(inner); err != nil {
		t.Fatal(err)
	}
	finish()
	if err := os.Mkdir(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := acquire(imageBytes + 1); err == nil {
		t.Fatal("reused the charge for a shifted image size")
	}
	finish, err = acquire(imageBytes)
	if err != nil || stage.budget.Observe() != first {
		t.Fatalf("clean inner retry double-charged or lost the reservation: %+v/%v", stage.budget.Observe(), err)
	}
	finish() // The second inner staging directory was not removed.
	residual := inner
	inner = filepath.Join(stage.path, "next-inner-attempt")
	if err := os.Mkdir(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := acquire(imageBytes); err == nil || stage.budget.Observe() != first {
		t.Fatalf("unresolved inner attempt reused or released its charge: %+v/%v", stage.budget.Observe(), err)
	}
	for _, path := range []string{inner, residual} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}
