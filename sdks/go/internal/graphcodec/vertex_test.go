package graphcodec

import (
	"math"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestMarshalVertexJSON(t *testing.T) {
	exp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ts := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		v    *pb.Vertex
		want string
	}{
		{
			name: "string with key and expiration",
			v: &pb.Vertex{
				Key:        "a",
				Expiration: timestamppb.New(exp),
				Value:      &pb.Vertex_String_{String_: "A"},
			},
			want: `{"key":"a","type":"string","value":"A","expiration":"2026-01-02T03:04:05Z"}`,
		},
		{
			name: "int64 without expiration",
			v:    &pb.Vertex{Value: &pb.Vertex_Int64{Int64: 42}},
			want: `{"type":"int64","value":42}`,
		},
		{
			name: "explicit year-one expiration retained",
			v: &pb.Vertex{
				Expiration: timestamppb.New(time.Time{}),
				Value:      &pb.Vertex_Int64{Int64: 42},
			},
			want: `{"type":"int64","value":42,"expiration":"0001-01-01T00:00:00Z"}`,
		},
		{
			name: "bool true",
			v:    &pb.Vertex{Value: &pb.Vertex_Bool{Bool: true}},
			want: `{"type":"bool","value":true}`,
		},
		{
			name: "bytes base64",
			v:    &pb.Vertex{Value: &pb.Vertex_Bytes{Bytes: []byte("hi")}},
			want: `{"type":"bytes","value":"aGk="}`,
		},
		{
			name: "timestamp RFC3339Nano",
			v:    &pb.Vertex{Value: &pb.Vertex_Timestamp{Timestamp: timestamppb.New(ts)}},
			want: `{"type":"timestamp","value":"2026-06-01T00:00:00Z"}`,
		},
		{
			name: "nil sentinel",
			v:    &pb.Vertex{Value: &pb.Vertex_Nil{Nil: true}},
			want: `{"type":"nil","value":null}`,
		},
		{
			name: "duration",
			v:    &pb.Vertex{Value: &pb.Vertex_Duration{Duration: durationpb.New(90 * time.Minute)}},
			want: `{"type":"duration","value":"1h30m0s"}`,
		},
		{
			name: "nil vertex",
			v:    nil,
			want: `{"type":"unset","value":null}`,
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			got, err := MarshalVertexJSON(tt.v)
			if err != nil {
				t.Fatalf("MarshalVertexJSON() error = %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("MarshalVertexJSON() got = %s, want %s", got, tt.want)
			}
		})
	}
}

// TestVertexJSON_RoundTrip exercises MarshalVertexJSON ↔ UnmarshalVertexJSON
// across every value type, including int64/uint64 magnitudes above 2^53
// (which would corrupt through a float64 intermediate) and a value-bearing
// expiration.
func TestVertexJSON_RoundTrip(t *testing.T) {
	exp := time.Date(2026, 6, 18, 12, 30, 45, 123456789, time.UTC)
	cases := []*pb.Vertex{
		{Key: "f32", Value: &pb.Vertex_Float32{Float32: 1.5}},
		{Key: "f64", Value: &pb.Vertex_Float64{Float64: 3.141592653589793}},
		{Key: "i32", Value: &pb.Vertex_Int32{Int32: -42}},
		{Key: "i64max", Value: &pb.Vertex_Int64{Int64: math.MaxInt64}},
		{Key: "i64min", Value: &pb.Vertex_Int64{Int64: math.MinInt64}},
		{Key: "u32", Value: &pb.Vertex_Uint32{Uint32: 42}},
		{Key: "u64max", Value: &pb.Vertex_Uint64{Uint64: math.MaxUint64}},
		{Key: "bool", Value: &pb.Vertex_Bool{Bool: true}},
		{Key: "str", Value: &pb.Vertex_String_{String_: "héllo \"world\"\n"}},
		{Key: "bytes", Value: &pb.Vertex_Bytes{Bytes: []byte{0x00, 0x01, 0xff, 0x7f}}},
		{Key: "ts", Value: &pb.Vertex_Timestamp{Timestamp: timestamppb.New(exp)}},
		{Key: "dur", Value: &pb.Vertex_Duration{Duration: durationpb.New(90*time.Minute + 500*time.Millisecond)}},
		{Key: "nilval", Value: &pb.Vertex_Nil{Nil: true}},
		{Key: "noval"},
		{Key: "withexp", Expiration: timestamppb.New(exp), Value: &pb.Vertex_String_{String_: "x"}},
		{Key: "yearone", Expiration: timestamppb.New(time.Time{})},
		{Key: "fractional", Expiration: timestamppb.New(time.Unix(0, 500_000_000).UTC())},
	}
	for _, want := range cases {
		b, err := MarshalVertexJSON(want)
		if err != nil {
			t.Fatalf("%s: marshal: %v", want.Key, err)
		}
		got, err := UnmarshalVertexJSON(b)
		if err != nil {
			t.Fatalf("%s: unmarshal: %v (json=%s)", want.Key, err, b)
		}
		if !proto.Equal(got, want) {
			t.Errorf("%s round-trip mismatch:\n got=%v\nwant=%v\njson=%s", want.Key, got, want, b)
		}
	}
}
