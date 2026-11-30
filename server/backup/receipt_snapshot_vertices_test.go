package backup

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestReceiptVertexIndexExactMembershipAndScratchIntegrity(t *testing.T) {
	dir := t.TempDir()
	idx, err := newReceiptVertexIndex(dir, ReceiptSnapshotCollectorLimits{
		MaxFrameBytes: 32, MaxGraphFrames: 8, MaxCanonicalSpoolBytes: 128,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer idx.close()
	for _, key := range []string{"a", "a\x00", "aa", "b", "東"} {
		if err := idx.add(key); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.seal(); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]bool{"a": true, "a\x00": true, "aa": true, "a\x01": false, "ab": false, "": false, "東": true, "西": false} {
		got, err := idx.contains(t.Context(), key)
		if err != nil || got != want {
			t.Fatalf("contains %q = %t, %v; want %t", key, got, err, want)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("index left linked scratch: %v %v", entries, err)
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := idx.contains(canceled, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("membership ignored cancellation: %v", err)
	}
	if _, err := idx.keys.WriteAt([]byte{'z'}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.contains(t.Context(), "a"); !errors.Is(err, errReceiptSnapshotCollect) {
		t.Fatalf("membership accepted corrupted spool: %v", err)
	}
}
