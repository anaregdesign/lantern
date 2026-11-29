package keyspace

import (
	"errors"
	"strings"
	"testing"
)

func TestDataBoundary(t *testing.T) {
	for _, logical := range []string{"users:user1", "sys:roles:admin", "data:users:user1", "Data:x", "日本語:é", "e\u0301", "*", "a\x00b"} {
		t.Run(logical, func(t *testing.T) {
			key, err := ParseLogicalKey(logical)
			if err != nil {
				t.Fatal(err)
			}
			physical := key.DataKey()
			if physical.String() != "data:"+logical {
				t.Fatalf("encode = %q", physical)
			}
			decoded, err := DecodeDataKey(physical.String())
			if err != nil || decoded != key {
				t.Fatalf("decode = %q, %v", decoded, err)
			}
			prefix, err := ParseLogicalPrefix(logical)
			if err != nil || !strings.HasPrefix(physical.String(), prefix.DataKeyPrefix().String()) {
				t.Fatalf("prefix = %v, %v", prefix, err)
			}
		})
	}
	if got, err := ParseLogicalPrefix(""); err != nil || got.DataKeyPrefix().String() != DataPrefix {
		t.Fatalf("empty prefix = %v, %v", got, err)
	}
	if _, err := ParseLogicalPrefix("\xff"); !errors.Is(err, ErrInvalidKey) {
		t.Fatal("invalid UTF-8 prefix admitted")
	}
	for _, logical := range []string{"", "\xff"} {
		if _, err := ParseLogicalKey(logical); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("invalid logical %q admitted", logical)
		}
	}
	for _, physical := range []string{"sys:roles:admin", "data:", "users:user1", "Data:x", "data:\xff"} {
		if _, err := ParseDataKey(physical); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("invalid physical %q admitted", physical)
		}
	}
}
