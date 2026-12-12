//go:build unix

package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/anaregdesign/lantern/core/privatefile"
)

var errFixtureOperatorCustody = errors.New("invalid or unsafe fixture operator custody")

func retainFixtureOperatorKey(fixtureDirectory, outputPath string, key ed25519.PrivateKey) error {
	if len(key) != ed25519.PrivateKeySize || !filepath.IsAbs(fixtureDirectory) ||
		!filepath.IsAbs(outputPath) || filepath.Clean(outputPath) != outputPath {
		return errFixtureOperatorCustody
	}
	fixture, err := os.Stat(fixtureDirectory)
	if err != nil || !fixture.IsDir() {
		return errFixtureOperatorCustody
	}
	parentPath := filepath.Dir(outputPath)
	parent := fixtureOperatorDirectory(parentPath, fixture)
	if parent == nil {
		return errFixtureOperatorCustody
	}
	custody, err := os.OpenRoot(parentPath)
	if err != nil {
		return errFixtureOperatorCustody
	}
	defer custody.Close()
	directory, err := custody.Open(".")
	if err != nil {
		return errFixtureOperatorCustody
	}
	defer directory.Close()
	opened, err := directory.Stat()
	if err != nil || !os.SameFile(parent, opened) {
		return errFixtureOperatorCustody
	}

	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return errFixtureOperatorCustody
	}
	defer clear(der)
	name := filepath.Base(outputPath)
	file, err := custody.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errFixtureOperatorCustody
	}
	if err = file.Chmod(0600); err == nil {
		err = privatefile.Check(file)
	}
	if err == nil {
		err = pem.Encode(file, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil && closeErr == nil && directory.Sync() == nil {
		return nil
	}
	_ = custody.Remove(name)
	_ = directory.Sync()
	return errFixtureOperatorCustody
}

func fixtureOperatorDirectory(parentPath string, fixture os.FileInfo) os.FileInfo {
	var parent os.FileInfo
	const specialModes = os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	effectiveUID := os.Geteuid()
	for path := parentPath; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || os.SameFile(info, fixture) {
			return nil
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		owner := int(stat.Uid)
		if path == parentPath {
			if owner != effectiveUID || info.Mode()&(os.ModePerm|specialModes) != 0700 {
				return nil
			}
			parent = info
		} else if (owner != 0 && owner != effectiveUID) ||
			(info.Mode().Perm()&022 != 0 && info.Mode()&os.ModeSticky == 0) {
			return nil
		}
		if filepath.Dir(path) == path {
			return parent
		}
	}
}
