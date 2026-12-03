// Package keyspace defines the storage domains owned by the Server. Public
// callers always supply logical data keys; internal callers use physical keys.
package keyspace

import (
	"errors"
	"strings"
	"unicode/utf8"
)

const (
	Version    = "namespaced-v1"
	DataPrefix = "data:"
	SysPrefix  = "sys:"
)

var ErrInvalidKey = errors.New("invalid storage key")

// LogicalKey identifies a vertex in the public namespace.
type LogicalKey string

// PhysicalKey identifies a vertex in storage.
type PhysicalKey string

// LogicalPrefix selects public keys. The empty prefix includes all keys.
type LogicalPrefix string

// PhysicalPrefix selects a range within a storage namespace.
type PhysicalPrefix string

func (key LogicalKey) Encode() (PhysicalKey, error) {
	if key == "" || !utf8.ValidString(string(key)) {
		return "", ErrInvalidKey
	}
	return PhysicalKey(DataPrefix + string(key)), nil
}

// Validate checks the logical prefix before allocating its physical encoding.
func (prefix LogicalPrefix) Validate() error {
	if !utf8.ValidString(string(prefix)) {
		return ErrInvalidKey
	}
	return nil
}

func (prefix LogicalPrefix) Encode() (PhysicalPrefix, error) {
	if err := prefix.Validate(); err != nil {
		return "", err
	}
	return PhysicalPrefix(DataPrefix + string(prefix)), nil
}

func (key PhysicalKey) Decode() (LogicalKey, error) {
	logical, ok := strings.CutPrefix(string(key), DataPrefix)
	if !ok || logical == "" || !utf8.ValidString(logical) {
		return "", ErrInvalidKey
	}
	return LogicalKey(logical), nil
}

func (prefix PhysicalPrefix) Decode() (LogicalPrefix, error) {
	logical, ok := strings.CutPrefix(string(prefix), DataPrefix)
	if !ok || !utf8.ValidString(logical) {
		return "", ErrInvalidKey
	}
	return LogicalPrefix(logical), nil
}
