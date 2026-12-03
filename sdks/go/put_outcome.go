package client

import (
	"fmt"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// PutOutcome is the server-authoritative result for one idempotent Put.
// The zero value is never returned by this SDK; receiving UNSPECIFIED or an
// unknown wire value is treated as a protocol error.
type PutOutcome uint8

const (
	PutOutcomeAppliedAndLive PutOutcome = iota + 1
	PutOutcomeExpired
	PutOutcomeConditionNotMet
	PutOutcomeSuperseded
)

// String returns the stable wire-contract name of the outcome.
func (o PutOutcome) String() string {
	switch o {
	case PutOutcomeAppliedAndLive:
		return "APPLIED_AND_LIVE"
	case PutOutcomeExpired:
		return "EXPIRED"
	case PutOutcomeConditionNotMet:
		return "CONDITION_NOT_MET"
	case PutOutcomeSuperseded:
		return "SUPERSEDED"
	default:
		return fmt.Sprintf("PutOutcome(%d)", o)
	}
}

func putOutcomeFromProto(outcome pb.PutOutcome) (PutOutcome, error) {
	switch outcome {
	case pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE:
		return PutOutcomeAppliedAndLive, nil
	case pb.PutOutcome_PUT_OUTCOME_EXPIRED:
		return PutOutcomeExpired, nil
	case pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET:
		return PutOutcomeConditionNotMet, nil
	case pb.PutOutcome_PUT_OUTCOME_SUPERSEDED:
		return PutOutcomeSuperseded, nil
	default:
		return 0, fmt.Errorf("lantern: server returned unknown Put outcome %d", outcome)
	}
}

func vertexPutResults(inputs []VertexInput, outcomes []pb.PutOutcome) ([]VertexPutResult, error) {
	if len(outcomes) != len(inputs) {
		return nil, fmt.Errorf("lantern: server returned %d Put outcomes for %d vertices", len(outcomes), len(inputs))
	}
	results := make([]VertexPutResult, len(inputs))
	for i, outcome := range outcomes {
		typed, err := putOutcomeFromProto(outcome)
		if err != nil {
			return nil, err
		}
		results[i] = VertexPutResult{Key: inputs[i].Key, Outcome: typed}
	}
	return results, nil
}

func edgePutResults(inputs []EdgeInput, outcomes []pb.PutOutcome) ([]EdgePutResult, error) {
	if len(outcomes) != len(inputs) {
		return nil, fmt.Errorf("lantern: server returned %d Put outcomes for %d edges", len(outcomes), len(inputs))
	}
	results := make([]EdgePutResult, len(inputs))
	for i, outcome := range outcomes {
		typed, err := putOutcomeFromProto(outcome)
		if err != nil {
			return nil, err
		}
		results[i] = EdgePutResult{Tail: inputs[i].Tail, Head: inputs[i].Head, Outcome: typed}
	}
	return results, nil
}

func clientBoundedPutOutcome(outcome PutOutcome, initiallyLive bool, expiration, observedAt time.Time) PutOutcome {
	if outcome == PutOutcomeAppliedAndLive && (!initiallyLive || (!expiration.IsZero() && !expiration.After(observedAt))) {
		return PutOutcomeExpired
	}
	return outcome
}

func initiallyLiveAt(expiration, observedAt time.Time) bool {
	return expiration.IsZero() || expiration.After(observedAt)
}

func vertexInitialLiveness(inputs []VertexInput, observedAt time.Time) []bool {
	live := make([]bool, len(inputs))
	for i := range inputs {
		live[i] = initiallyLiveAt(inputs[i].Expiration, observedAt)
	}
	return live
}

func edgeInitialLiveness(inputs []EdgeInput, observedAt time.Time) []bool {
	live := make([]bool, len(inputs))
	for i := range inputs {
		live[i] = initiallyLiveAt(inputs[i].Expiration, observedAt)
	}
	return live
}

func clientBoundedVertexPutResults(results []VertexPutResult, inputs []VertexInput, initiallyLive []bool, observedAt time.Time) []VertexPutResult {
	for i := range results {
		results[i].Outcome = clientBoundedPutOutcome(results[i].Outcome, initiallyLive[i], inputs[i].Expiration, observedAt)
	}
	return results
}

func clientBoundedEdgePutResults(results []EdgePutResult, inputs []EdgeInput, initiallyLive []bool, observedAt time.Time) []EdgePutResult {
	for i := range results {
		results[i].Outcome = clientBoundedPutOutcome(results[i].Outcome, initiallyLive[i], inputs[i].Expiration, observedAt)
	}
	return results
}
