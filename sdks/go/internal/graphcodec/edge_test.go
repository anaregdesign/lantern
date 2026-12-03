package graphcodec

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestEdgeJSON_RoundTrip(t *testing.T) {
	exp := time.Date(2026, 6, 18, 12, 0, 0, 0, time.UTC)
	cases := []*pb.Edge{
		{Tail: "a", Head: "b", Weight: 1.5},
		{Tail: "a", Head: "b", Weight: -2.25, Expiration: timestamppb.New(exp)},
		{Tail: "x:1", Head: "x:2", Weight: 0},
		{Tail: "year", Head: "one", Expiration: timestamppb.New(time.Time{})},
		{Tail: "fraction", Head: "second", Expiration: timestamppb.New(time.Unix(0, 500_000_000).UTC())},
	}
	for i, want := range cases {
		b, err := MarshalEdgeJSON(want)
		if err != nil {
			t.Fatalf("[%d] marshal: %v", i, err)
		}
		got, err := UnmarshalEdgeJSON(b)
		if err != nil {
			t.Fatalf("[%d] unmarshal: %v", i, err)
		}
		if !proto.Equal(got, want) {
			t.Errorf("[%d] round-trip mismatch: got=%v want=%v json=%s", i, got, want, b)
		}
	}
}
