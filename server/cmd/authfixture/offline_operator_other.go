//go:build !unix

package main

import (
	"crypto/ed25519"
	"errors"
)

func retainFixtureOperatorKey(string, string, ed25519.PrivateKey) error {
	return errors.New("fixture operator custody requires Unix ownership checks")
}
