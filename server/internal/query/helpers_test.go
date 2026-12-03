package query

import (
	"crypto/sha256"
	"fmt"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/proto"
)

var testSearchHits = HitOwnership[*pb.SearchHit]{
	Bytes: func(hit *pb.SearchHit) int64 { return int64(proto.Size(hit)) + 24 },
	Clone: proto.CloneOf[*pb.SearchHit],
}

type testSearchEngine = Engine[*pb.SearchHit]
type testSearchSessionStore = searchSessionStore[*pb.SearchHit]

func newTestSearchEngine(limits Limits) *testSearchEngine {
	return New(limits, testSearchHits)
}

func newTestSearchSessionStore(limits Limits, workspace *searchSessionWorkspace) *testSearchSessionStore {
	return newSearchSessionStore(limits, workspace, testSearchHits)
}

func bindSearchTestRequest(request Request) Request {
	query, prefix, opts := request.Query, request.Prefix, request.Options
	request.CursorHash = func(limit uint32, projection Projection) ([32]byte, error) {
		return sha256.Sum256(fmt.Appendf(nil, "%q %q %+v %d %d", query, prefix, opts, limit, projection)), nil
	}
	return request
}
