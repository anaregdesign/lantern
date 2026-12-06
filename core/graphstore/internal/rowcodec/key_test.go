package rowcodec

import (
	"errors"
	"testing"
)

func TestValidateEdgeKeyFields(t *testing.T) {
	header, err := FamilyPrefix(1, EdgeFamily)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, fields string
		valid        bool
	}{
		{name: "escaped endpoints", fields: "\x00\xffa\x00\x00b\x00\xff\x00\x00", valid: true},
		{name: "empty then nonempty", fields: "\x00\x00\x00\xff\xff\x00\x00", valid: true},
		{name: "nonempty then empty", fields: "a\x00\xffa\x00\x00\x00\x00", valid: true},
		{name: "truncated terminator", fields: "a\x00\x00b\x00"},
		{name: "missing second field", fields: "a\x00\x00"},
		{name: "invalid escape", fields: "a\x00\x01b\x00\x00c\x00\x00"},
		{name: "invalid second escape", fields: "a\x00\x00b\x00\x02\x00\x00"},
		{name: "extra field", fields: "a\x00\x00b\x00\x00\x00\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := append(append([]byte(nil), header...), tc.fields...)
			tuple, decodeErr := EdgeTupleCodec.Decode(raw)
			if (decodeErr == nil) != tc.valid {
				t.Fatalf("ordered decoder validity = %t, want %t: %v", decodeErr == nil, tc.valid, decodeErr)
			}
			first, second, err := SplitEdgeKeyFields(raw[len(header):])
			if tc.valid && err != nil || !tc.valid && !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("borrowed field validity = %t, want %t: %v", err == nil, tc.valid, err)
			}
			if tc.valid && (string(first) != string(AppendKeyString(nil, tuple.Tail)) ||
				string(second) != string(AppendKeyString(nil, tuple.Head))) {
				t.Fatalf("borrowed fields = %x, %x for decoded %q, %q", first, second, tuple.Tail, tuple.Head)
			}
		})
	}
}
