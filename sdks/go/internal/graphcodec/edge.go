package graphcodec

import (
	"encoding/json"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// MarshalEdgeJSON renders an Edge as {tail,head,weight,expiration}, the
// edge sibling of MarshalVertexJSON used by the NDJSON backup codec.
// Expiration is RFC3339Nano and omitted when the edge is permanent.
func MarshalEdgeJSON(e *pb.Edge) ([]byte, error) {
	out := struct {
		Tail       string  `json:"tail"`
		Head       string  `json:"head"`
		Weight     float32 `json:"weight"`
		Expiration string  `json:"expiration,omitempty"`
	}{Tail: e.GetTail(), Head: e.GetHead(), Weight: e.GetWeight()}
	if e.GetExpiration() != nil {
		out.Expiration = e.GetExpiration().AsTime().Format(time.RFC3339Nano)
	}
	return json.Marshal(out)
}

// UnmarshalEdgeJSON is the inverse of MarshalEdgeJSON. Extra fields (e.g. a
// "kind" discriminator) are ignored.
func UnmarshalEdgeJSON(data []byte) (*pb.Edge, error) {
	var raw struct {
		Tail       string  `json:"tail"`
		Head       string  `json:"head"`
		Weight     float32 `json:"weight"`
		Expiration string  `json:"expiration"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	expiration, err := parseJSONExpiration(raw.Expiration, "edge")
	if err != nil {
		return nil, err
	}
	e := &pb.Edge{Tail: raw.Tail, Head: raw.Head, Weight: raw.Weight, Expiration: expiration}
	return e, nil
}
