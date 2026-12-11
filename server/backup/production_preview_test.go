package backup

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestRetentionPreviewBoundsPrivatePointCensus(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig(t.TempDir())
	b := testBackupper(t, cfg)
	stats, err := b.BackupNow(ctx)
	if err != nil || stats.PointID == 0 || stats.Bytes <= 0 {
		t.Fatalf("native recovery point = %+v, %v", stats, err)
	}
	name := graphPointPrefix(cfg.InstanceID) + graphPointID(stats.PointID)
	point := filepath.Join(cfg.Dir, name)
	raw, err := os.ReadFile(filepath.Join(point, cutFile))
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("%d:%s:%d:%x\n", stats.PointID, name, stats.Bytes, sha256.Sum256(raw))
	wantFingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(line)))
	complete, err := b.PreviewRetention(ctx, 1)
	if err != nil || !complete.Complete || complete.ValidBackups != 1 || complete.ValidBytes != stats.Bytes ||
		complete.PruneBackups != 0 || complete.Fingerprint != wantFingerprint {
		t.Fatalf("verified preview = %+v, %v, want %d B and fingerprint %s", complete, err, stats.Bytes, wantFingerprint)
	}
	assertLimited := func(t *testing.T, p RetentionPreview, err error) {
		t.Helper()
		if !errors.Is(err, ErrRetentionPreviewLimit) || p.Complete || p.Fingerprint != "" || p.PruneBackups != 0 {
			t.Fatalf("unsafe preview = %+v, %v, want incomplete with no fingerprint", p, err)
		}
	}
	t.Run("finite byte boundary", func(t *testing.T) {
		exact, err := b.previewRetention(ctx, 1, stats.Bytes, 1)
		if err != nil || exact != complete {
			t.Fatalf("exact byte admission = %+v, %v, want %+v", exact, err, complete)
		}
		image := filepath.Join(point, nativeImage)
		members, err := os.ReadDir(image)
		if err != nil {
			t.Fatal(err)
		}
		pointMembers, err := os.ReadDir(point)
		if err != nil {
			t.Fatal(err)
		}
		// Inject directory order with cut.json before image so the one-byte
		// shortfall occurs within the image even on unordered filesystems.
		if len(pointMembers) != 2 || pointMembers[0].Name() != cutFile ||
			pointMembers[1].Name() != nativeImage {
			t.Fatalf("unexpected recovery point members: %v", pointMembers)
		}
		extraRead := errors.New("read past the image batch that exceeds the byte allowance")
		batch := &receiptBackupStaticReadDir{entries: members, readErr: extraRead}
		open := b.fs.openDir
		b.fs.openDir = func(path string) (receiptBackupReadDir, error) {
			if path == point {
				return &receiptBackupStaticReadDir{entries: pointMembers}, nil
			}
			if path == image {
				return batch, nil
			}
			return open(path)
		}
		t.Cleanup(func() { b.fs.openDir = open })
		under, err := b.previewRetention(ctx, 1, stats.Bytes-1, 1)
		assertLimited(t, under, err)
		if batch.index == 0 || batch.readErr != extraRead {
			t.Fatal("census did not stop in the image batch that exceeds the byte allowance")
		}
	})
	t.Run("count malformed regular bytes", func(t *testing.T) {
		dir := filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(1))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(dir); err != nil {
				t.Error(err)
			}
		})
		stray := filepath.Join(dir, "unrecognized")
		const contents = "malformed"
		if err := os.WriteFile(stray, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(stray); err != nil {
				t.Error(err)
			}
		})
		total := stats.Bytes + int64(len(contents))
		exact, err := b.previewRetention(ctx, 1, total, 2)
		if err != nil || exact != complete {
			t.Fatalf("flat malformed candidate changed catalog = %+v, %v", exact, err)
		}
		under, err := b.previewRetention(ctx, 1, total-1, 2)
		assertLimited(t, under, err)
	})
	t.Run("admitted image still verifies checksums", func(t *testing.T) {
		current := filepath.Join(point, nativeImage, "CURRENT")
		data, err := os.ReadFile(current)
		if err != nil {
			t.Fatal(err)
		}
		data[0] ^= 1
		if err := os.WriteFile(current, data, 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			data[0] ^= 1
			if err := os.WriteFile(current, data, 0600); err != nil {
				t.Error(err)
			}
		})
		p, err := b.PreviewRetention(ctx, 1)
		if err != nil || !p.Complete || p.ValidBackups != 0 || p.Fingerprint == wantFingerprint {
			t.Fatalf("corrupted native image remained valid in preview = %+v, %v", p, err)
		}
	})
	for _, relative := range []string{"unexpected", filepath.Join(nativeImage, "unexpected")} {
		t.Run("unsupported directory "+relative, func(t *testing.T) {
			dir := filepath.Join(point, relative)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			open := b.fs.openDir
			b.fs.openDir = func(path string) (receiptBackupReadDir, error) {
				if path == dir {
					t.Error("census opened a directory outside the private point layout")
				}
				return open(path)
			}
			t.Cleanup(func() { b.fs.openDir = open })
			p, err := b.PreviewRetention(ctx, 1)
			assertLimited(t, p, err)
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			retry, err := b.PreviewRetention(ctx, 1)
			if err != nil || retry != complete {
				t.Fatalf("preview after removing unsupported directory = %+v, %v, want %+v", retry, err, complete)
			}
		})
	}
}

func TestRetentionPreviewBoundsZeroByteMembersAcrossCandidates(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig(t.TempDir())
	b := testBackupper(t, cfg)
	for id := uint64(1); id <= 2; id++ {
		point := filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(id))
		if err := os.Mkdir(point, 0700); err != nil {
			t.Fatal(err)
		}
		for member := range 5 {
			if err := os.WriteFile(filepath.Join(point, fmt.Sprintf("empty-%d", member)), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// With zero byte allowance, only the fixed member allowance for two
	// candidates remains. Both malformed candidates fit but are not verified.
	exact, err := b.previewRetention(ctx, 1, 0, 2)
	if err != nil || !exact.Complete || exact.Fingerprint == "" || exact.ValidBackups != 0 {
		t.Fatalf("exact zero-byte sample = %+v, %v", exact, err)
	}
	point := filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(1))
	if err := os.WriteFile(filepath.Join(point, "one-more"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	exceeded, err := b.previewRetention(ctx, 1, 0, 2)
	if !errors.Is(err, ErrRetentionPreviewLimit) || exceeded.Complete || exceeded.Fingerprint != "" {
		t.Fatalf("extra zero-byte member produced %+v, %v, want incomplete", exceeded, err)
	}
}

func TestRetentionPreviewOwnedValidCatalogAndNoMutation(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.Retain = 0
	b := testBackupper(t, cfg)
	foreign := testBackupper(t, Config{Dir: cfg.Dir, InstanceID: "foreign"})
	if _, err := foreign.BackupNow(t.Context()); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := b.BackupNow(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(cfg.Dir, graphPointPrefix(cfg.InstanceID)+graphPointID(2)), 0700); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	p, err := b.PreviewRetention(t.Context(), 1)
	if err != nil || !p.Complete || p.ValidBackups != 3 || p.PruneBackups != 2 || p.PruneBytes == 0 || p.Fingerprint == "" {
		t.Fatal(p, err)
	}
	after, err := os.ReadDir(cfg.Dir)
	if err != nil || len(before) != len(after) {
		t.Fatal("mutated catalog", err)
	}
	for _, limits := range []struct {
		bytes int64
		count int
	}{{1, 10}, {1 << 30, 1}} {
		p, err := b.previewRetention(t.Context(), 1, limits.bytes, limits.count)
		if !errors.Is(err, ErrRetentionPreviewLimit) || p.Complete {
			t.Fatal(p, err)
		}
	}
}
