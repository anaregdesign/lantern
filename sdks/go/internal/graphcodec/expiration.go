package graphcodec

import (
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
)

func parseJSONExpiration(raw, kind string) (*timestamppb.Timestamp, error) {
	if raw == "" {
		return nil, nil
	}
	expiration, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, fmt.Errorf("%s expiration: %w", kind, err)
	}
	return timestamppb.New(expiration), nil
}
