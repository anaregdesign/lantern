package replicationstatus

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
)

func TestIsTransientGap(t *testing.T) {
	for _, reason := range []string{ReasonSubscriberStreamClosed, ReasonPublicationFault} {
		t.Run(reason, func(t *testing.T) {
			err := TransientGap(reason, errors.New("gapped"))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("gap status = %v", err)
			}
			transient, classifyErr := IsTransientGap(err)
			if classifyErr != nil || !transient {
				t.Fatalf("classify %v = (%t, %v), want transient", err, transient, classifyErr)
			}
		})
	}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"retained history", connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped: missing origin"))},
		{"unknown reason", TransientGap("UNKNOWN_REASON", errors.New("gapped"))},
		{"other code", connect.NewError(connect.CodeUnavailable, errors.New("peer unavailable"))},
		{"other domain", func() error {
			detail, err := connect.NewErrorDetail(&errdetails.ErrorInfo{
				Reason: ReasonSubscriberStreamClosed, Domain: "other.example",
			})
			if err != nil {
				t.Fatal(err)
			}
			gap := connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped"))
			gap.AddDetail(detail)
			return gap
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transient, err := IsTransientGap(tc.err)
			if err != nil || transient {
				t.Fatalf("classify %v = (%t, %v), want non-transient", tc.err, transient, err)
			}
		})
	}
}

func TestRetainedHistoryRequiresOnePositiveGapDetail(t *testing.T) {
	verified := RetainedHistoryMissing(errors.New("missing committed prefix"))
	if missing, err := IsRetainedHistoryMissing(verified); !missing || err != nil || connect.CodeOf(verified) != connect.CodeFailedPrecondition {
		t.Fatalf("typed retained history = %t, %v", missing, err)
	}
	for _, failure := range []error{
		connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped")),
		TransientGap(ReasonSubscriberStreamClosed, errors.New("gapped")),
		TransientGap(ReasonPublicationFault, errors.New("gapped")),
	} {
		if missing, err := IsRetainedHistoryMissing(failure); missing || err != nil {
			t.Fatalf("unproved gap %v = %t, %v", failure, missing, err)
		}
	}
	var status *connect.Error
	if !errors.As(verified, &status) {
		t.Fatal("retained history error lost its Connect status")
	}
	status.AddDetail(status.Details()[0])
	if missing, err := IsRetainedHistoryMissing(status); missing || err == nil {
		t.Fatalf("duplicate retained history evidence = %t, %v", missing, err)
	}
}
