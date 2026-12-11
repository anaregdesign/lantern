package provider

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

func TestAuthorSnapshotArtifactPublicationConfig(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "publication-spool")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(root, "snapshot.las")
	settings := []string{
		envconfig.DataAuthorSnapshotArtifactFile.Key() + "=" + artifact,
		envconfig.DataAuthorSnapshotSpoolDir.Key() + "=" + directory,
	}
	cfg := &Config{PeerPlane: PeerPlaneConfig{ListenAddress: "127.0.0.1:6381"},
		Receipts: ReceiptConfig{Mode: ReceiptModeRestart}}
	cfg.Cache.DataDir = filepath.Join(root, "graph")
	cfg.Cache.authorCustodyFile = filepath.Join(root, "custody")
	publication, err := loadAuthorSnapshotPublicationConfig(envconfig.NewReader(settings), cfg)
	if err != nil || publication.artifact != artifact || publication.spool.Directory != directory {
		t.Fatalf("could not configure the independent publication spool: %+v, %v", publication, err)
	}
	if _, err := loadAuthorSnapshotPublicationConfig(envconfig.NewReader(settings[:1]), cfg); err == nil {
		t.Fatal("accepted publication without a spool directory")
	}
	cfg.Cache.DataDir = directory
	if _, err := loadAuthorSnapshotPublicationConfig(envconfig.NewReader(settings), cfg); err == nil {
		t.Fatal("accepted the Graph directory as the publication spool")
	}
	cfg.Cache.DataDir = filepath.Join(root, "graph")
	cfg.Cache.authorCustodyFile = ""
	if _, err := loadAuthorSnapshotPublicationConfig(envconfig.NewReader(settings), cfg); err == nil {
		t.Fatal("accepted publication without enrolled custody")
	}
}
