//go:build unix

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRetainFixtureOperatorKey(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(dir, "fixture")
	parent := filepath.Join(dir, "custody")
	inFixture := filepath.Join(fixture, "nested")
	broadParent := filepath.Join(dir, "broad")
	broadChild := filepath.Join(broadParent, "custody")
	for _, path := range []string{fixture, parent, inFixture, broadParent, broadChild} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(broadParent, 0777); err != nil {
		t.Fatal(err)
	}
	fixtureAlias := filepath.Join(dir, "fixture-alias")
	parentAlias := filepath.Join(dir, "custody-alias")
	path := filepath.Join(parent, "operator.pem")
	link := filepath.Join(parent, "link.pem")
	absent := filepath.Join(parent, "absent.pem")
	for _, pair := range [][2]string{{fixture, fixtureAlias}, {parent, parentAlias}, {absent, link}} {
		if err := os.Symlink(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)

	for _, tc := range []struct {
		name    string
		fixture string
		path    string
	}{
		{"relative path", fixture, "operator.pem"},
		{"unclean path", fixture, parent + "/../custody/operator.pem"},
		{"missing directory", fixture, filepath.Join(dir, "missing", "operator.pem")},
		{"inside fixture", fixture, filepath.Join(inFixture, "operator.pem")},
		{"fixture alias", fixtureAlias, filepath.Join(inFixture, "operator.pem")},
		{"symlinked parent", fixture, filepath.Join(parentAlias, "operator.pem")},
		{"output symlink", fixture, link},
		{"broad parent", fixture, filepath.Join(broadParent, "operator.pem")},
		{"broad ancestor", fixture, filepath.Join(broadChild, "operator.pem")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := retainFixtureOperatorKey(tc.fixture, tc.path, key); !errors.Is(err, errFixtureOperatorCustody) {
				t.Fatal("unsafe operator custody accepted")
			}
		})
	}
	if _, err := os.Stat(absent); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("operator file followed its output symlink")
	}
	if err := retainFixtureOperatorKey(fixture, path, key[:ed25519.SeedSize]); !errors.Is(err, errFixtureOperatorCustody) {
		t.Fatal("invalid private key accepted")
	}
	if err := retainFixtureOperatorKey(fixture, path, key); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Fatal("operator key is not an owner-only regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) != 0 {
		t.Fatal("operator file does not contain one private key PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	stored, ok := parsed.(ed25519.PrivateKey)
	if err != nil || !ok || !bytes.Equal(stored, key) {
		t.Fatal("operator PKCS#8 key differs from the fixture signer")
	}
	_, replacement, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(replacement)
	if err := retainFixtureOperatorKey(fixture, path, replacement); !errors.Is(err, errFixtureOperatorCustody) {
		t.Fatal("operator file could be replaced")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, raw) {
		t.Fatal("existing operator file changed")
	}
}
