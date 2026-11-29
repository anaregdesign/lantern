package keyspace

import (
	"errors"
	"strings"
	"testing"
)

func TestDataBoundary(t *testing.T) {
	for _, logical := range []string{"users:user1", "sys:roles:admin", "data:users:user1", "Data:x", "日本語:é", "e\u0301", "*", "a\x00b"} {
		t.Run(logical, func(t *testing.T) {
			physical, err := LogicalKey(logical).Encode()
			if err != nil || string(physical) != "data:"+logical {
				t.Fatalf("encode = %q, %v", physical, err)
			}
			decoded, err := physical.Decode()
			if err != nil || string(decoded) != logical {
				t.Fatalf("decode = %q, %v", decoded, err)
			}
			prefix, err := LogicalPrefix(logical).Encode()
			if err != nil || !strings.HasPrefix(string(physical), string(prefix)) {
				t.Fatalf("prefix = %q, %v", prefix, err)
			}
		})
	}
	if got, err := LogicalPrefix("").Encode(); err != nil || got != DataPrefix {
		t.Fatalf("empty prefix = %q, %v", got, err)
	}
	for _, value := range []string{"", "users:", "sys:", "data:data:", "日本語"} {
		encoded, err := LogicalPrefix(value).Encode()
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := encoded.Decode()
		if err != nil || string(decoded) != value {
			t.Fatalf("prefix %q round trip = %q, %v", value, decoded, err)
		}
	}
	if _, err := LogicalPrefix("\xff").Encode(); err == nil {
		t.Fatal("invalid prefix accepted")
	}
	for _, value := range []PhysicalPrefix{"sys:", "users:", "data:\xff"} {
		if _, err := value.Decode(); err == nil {
			t.Fatalf("invalid physical prefix %q accepted", value)
		}
	}
	for _, logical := range []string{"", string([]byte{0xff})} {
		if _, err := LogicalKey(logical).Encode(); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("invalid logical %q admitted", logical)
		}
	}
	for _, physical := range []string{"sys:roles:admin", "data:", "users:user1", "Data:x", "data:\xff"} {
		if _, err := PhysicalKey(physical).Decode(); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("invalid physical %q admitted", physical)
		}
	}
}
