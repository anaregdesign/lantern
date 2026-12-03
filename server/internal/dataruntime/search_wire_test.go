package dataruntime

import (
	"crypto/sha256"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
)

func TestSearchWireCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		health  search.IndexHealth
		want    pb.SearchIndexHealth
	}{
		{"disabled", false, search.IndexHealthy, pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_DISABLED},
		{"healthy", true, search.IndexHealthy, pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_HEALTHY},
		{"incomplete", true, search.IndexIncomplete, pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_INCOMPLETE},
		{"unknown", true, "", pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_UNSPECIFIED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := query.DefaultLimits()
			limits.Enabled, limits.PositionsEnabled = tc.enabled, true
			stats := search.IndexMemoryStats{Health: tc.health, Documents: 3, RebuildCount: 2, LastRebuildDuration: time.Second, ExpirationPurged: 1, LastExpirationPurge: time.Millisecond}
			got := searchCapabilities(limits, stats)
			if got.GetIndexStats().GetHealth() != tc.want || got.GetPositionsEnabled() != tc.enabled || got.GetIndexStats().GetDocuments() != 3 {
				t.Fatalf("capabilities = %+v", got)
			}
			if got.GetConfigFingerprint() != query.ConfigFingerprint(limits) || got.GetIndexStats().GetLastRebuildDuration().AsDuration() != time.Second || got.GetIndexStats().GetLastExpirationPurgeDuration().AsDuration() != time.Millisecond {
				t.Fatalf("configuration/sample binding changed: %+v", got)
			}
		})
	}
}

func TestSearchCursorHashRetainsCanonicalProtobufIdentity(t *testing.T) {
	const keyScore = query.ProjectionKeyScore
	in := &pb.SearchVerticesRequest{Query: "alpha", Prefix: "data:", Limit: 99, Cursor: []byte("ignored")}
	raw := []byte{0x0a, 5, 'a', 'l', 'p', 'h', 'a', 0x10, 2, 0x1a, 5, 'd', 'a', 't', 'a', ':'}
	projection := []byte{0x30, 1}
	unknown := []byte{0x98, 0x06, 7} // field 99, varint 7
	for _, test := range []struct {
		name string
		opts *pb.SearchOptions
		tail []byte
	}{
		{"omitted options", nil, projection},
		{"explicit empty options", &pb.SearchOptions{}, append([]byte{0x22, 0}, projection...)},
		{"unknown option field", &pb.SearchOptions{}, []byte{0x22, 3, 0x98, 0x06, 7, 0x30, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			in.Options = test.opts
			if test.name == "unknown option field" {
				in.Options.ProtoReflect().SetUnknown(unknown)
			}
			in.ProtoReflect().SetUnknown(unknown)
			before := proto.CloneOf(in)
			request := searchRequestFromProto(in)
			got, err := request.CursorHash(2, keyScore)
			want := sha256.Sum256(append(append(append([]byte(nil), raw...), test.tail...), unknown...))
			if err != nil || got != want || !proto.Equal(in, before) {
				t.Fatalf("cursor binding=%x/%v, want %x, request retained=%t", got, err, want, proto.Equal(in, before))
			}
			if (request.Options == nil) != (test.opts == nil) {
				t.Fatal("logical request lost Search option presence")
			}
		})
	}
}

func TestSearchVertices_CursorPreservesProtobufOptionPresence(t *testing.T) {
	fb := newFakeBackend()
	fb.searchResults = []search.Result[string]{{ID: "a", Score: 2}, {ID: "b", Score: 1}}
	executor := NewExecutor(fb).WithSearchLimits(SearchLimits{Enabled: true, DefaultLimit: 1, MaxLimit: 1})
	in := &pb.SearchVerticesRequest{Query: "alpha"}
	first, err := executor.SearchVertices(t.Context(), in)
	if err != nil || len(first.GetNextCursor()) == 0 {
		t.Fatalf("fresh page = %v/%v", first, err)
	}
	in.Cursor = first.GetNextCursor()
	in.Options = &pb.SearchOptions{}
	if _, err := executor.SearchVertices(t.Context(), in); connect.CodeOf(err) != connect.CodeInvalidArgument ||
		SearchFailureReasonForTest(err) != pb.SearchErrorReason_SEARCH_CURSOR_INVALID {
		t.Fatalf("a newly present empty message reused the signed binding: %v", err)
	}
	in.Options = nil
	in.Limit = 99 // Both raw limits normalize to the selected page size.
	in.Projection = pb.SearchProjection_SEARCH_PROJECTION_KEY_SCORE
	next, err := executor.SearchVertices(t.Context(), in)
	if err != nil || len(next.GetHits()) != 1 || next.GetHits()[0].GetKey() != "b" || fb.searchCalls != 1 {
		t.Fatalf("cursor lost its snapshot after equivalent inner normalization: %v/%v, searches=%d", next, err, fb.searchCalls)
	}
}
