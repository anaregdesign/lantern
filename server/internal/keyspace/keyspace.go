// Package keyspace defines the storage domains owned by the Server. Public
// callers supply logical data keys; storage only uses physical keys.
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

// LogicalKey and LogicalPrefix represent validated public inputs. A prefix may
// be empty. Apparent namespaces in their text are ordinary user data.
type LogicalKey struct{ value string }
type LogicalPrefix struct{ value string }

// DataKey and DataKeyPrefix represent the physical identities and literal
// prefixes used by the generic graph.
type DataKey struct{ value string }
type DataKeyPrefix struct{ value string }

func ParseLogicalKey(value string) (LogicalKey, error) {
	if value == "" || !utf8.ValidString(value) {
		return LogicalKey{}, ErrInvalidKey
	}
	return LogicalKey{value}, nil
}

func ParseLogicalPrefix(value string) (LogicalPrefix, error) {
	if !utf8.ValidString(value) {
		return LogicalPrefix{}, ErrInvalidKey
	}
	return LogicalPrefix{value}, nil
}

func ParseDataKey(value string) (DataKey, error) {
	logical, ok := strings.CutPrefix(value, DataPrefix)
	if !ok || logical == "" || !utf8.ValidString(logical) {
		return DataKey{}, ErrInvalidKey
	}
	return DataKey{value}, nil
}

// DecodeDataKey validates the physical identity and exposes its public key.
func DecodeDataKey(value string) (LogicalKey, error) {
	physical, err := ParseDataKey(value)
	if err != nil {
		return LogicalKey{}, err
	}
	return physical.LogicalKey(), nil
}

func (key LogicalKey) DataKey() DataKey {
	return DataKey{DataPrefix + key.value}
}

func (prefix LogicalPrefix) DataKeyPrefix() DataKeyPrefix {
	return DataKeyPrefix{DataPrefix + prefix.value}
}

func (key DataKey) LogicalKey() LogicalKey {
	return LogicalKey{strings.TrimPrefix(key.value, DataPrefix)}
}

func (key LogicalKey) String() string       { return key.value }
func (key DataKey) String() string          { return key.value }
func (prefix DataKeyPrefix) String() string { return prefix.value }
