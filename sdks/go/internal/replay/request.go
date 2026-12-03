package replay

import pb "github.com/anaregdesign/lantern/pb/graph/v1"

// AllowsRequest is the code-enforced eligibility matrix at the wire
// boundary (#849): it classifies by the REQUEST message that is about to
// be (re)sent. ContribIDs only deduplicate while the contribution is live:
// an intervening Delete or expiration makes plain Add unsafe to replay.
// Unknown request types are NOT retryable — fail closed; the paired matrix
// test forces a classification for every public RPC method.
func AllowsRequest(req any) bool {
	switch r := req.(type) {
	case *pb.PutVertexRequest:
		return r.GetReceiptContext() == nil && !r.GetIfAbsent()
	case *pb.PutVerticesRequest:
		return r.GetReceiptContext() == nil && !r.GetIfAbsent()
	case *pb.AddEdgeRequest, *pb.AddEdgesRequest,
		*pb.DeleteVertexRequest, *pb.DeleteVerticesRequest,
		*pb.DeleteEdgeRequest, *pb.DeleteEdgesRequest,
		*pb.DeleteEdgeContributionRequest, *pb.DeleteEdgeContributionsRequest,
		*pb.DeleteVerticesByPrefixRequest, *pb.DeleteEdgesByPrefixRequest:
		return false
	case *pb.GetVertexRequest, *pb.GetVerticesRequest,
		*pb.GetEdgeRequest, *pb.GetEdgesRequest,
		*pb.PutEdgeRequest, *pb.PutEdgesRequest,
		*pb.ScanVerticesRequest, *pb.ScanVertexKeysRequest,
		*pb.ScanEdgesRequest, *pb.CountVerticesByPrefixRequest,
		*pb.SearchVerticesRequest, *pb.IlluminateRequest,
		*pb.GetServerStatusRequest, *pb.GetReplicationStatusRequest,
		*pb.GetReceiptCapabilityRequest, *pb.GetReceiptStatusRequest,
		*pb.GetReceiptStatusesRequest:
		return true
	}
	return false
}
