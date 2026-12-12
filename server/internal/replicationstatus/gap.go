package replicationstatus

import (
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
)

const (
	domain                       = "github.com/anaregdesign/lantern"
	ReasonSubscriberStreamClosed = "SUBSCRIBER_STREAM_CLOSED"
	ReasonPublicationFault       = "PUBLICATION_FAULT"
	reasonRetainedHistoryMissing = "RETAINED_HISTORY_MISSING"
)

// TransientGap preserves the gapped status while telling a peer that this
// responder cannot serve the current stream; only a retained-history gap
// requires a Snapshot of this responder.
func TransientGap(reason string, cause error) error {
	return gap(reason, cause)
}

// RetainedHistoryMissing certifies that the requested committed prefix cannot
// be supplied from the donor's retained Relay at this request cut.
func RetainedHistoryMissing(cause error) error {
	return gap(reasonRetainedHistoryMissing, cause)
}

func gap(reason string, cause error) error {
	detail, err := connect.NewErrorDetail(&errdetails.ErrorInfo{
		Reason: reason,
		Domain: domain,
	})
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("encode replication gap reason: %w", err))
	}
	gap := connect.NewError(connect.CodeFailedPrecondition, cause)
	gap.AddDetail(detail)
	return gap
}

// IsTransientGap recognizes interruptions that require a new Resume proof.
func IsTransientGap(err error) (bool, error) {
	reason, err := gapReason(err)
	return reason == ReasonSubscriberStreamClosed || reason == ReasonPublicationFault, err
}

// IsRetainedHistoryMissing recognizes the exact positive wire proof needed
// before a replication client starts an automatic peer Snapshot.
func IsRetainedHistoryMissing(err error) (bool, error) {
	reason, err := gapReason(err)
	return reason == reasonRetainedHistoryMissing, err
}

// IsPublicationFault recognizes a publication fault. Its effect depends on
// whether the failure came from the local application or a remote stream.
func IsPublicationFault(err error) (bool, error) {
	reason, err := gapReason(err)
	return reason == ReasonPublicationFault, err
}

func gapReason(err error) (string, error) {
	var gap *connect.Error
	if !errors.As(err, &gap) || gap.Code() != connect.CodeFailedPrecondition {
		return "", nil
	}
	var reason string
	found := false
	for _, detail := range gap.Details() {
		if detail.Type() != "google.rpc.ErrorInfo" {
			continue
		}
		value, decodeErr := detail.Value()
		if decodeErr != nil {
			return "", fmt.Errorf("decode replication gap reason: %w", decodeErr)
		}
		info, ok := value.(*errdetails.ErrorInfo)
		if !ok {
			return "", fmt.Errorf("replication gap reason has unexpected type %T", value)
		}
		if info.GetDomain() == domain {
			if found {
				return "", errors.New("ambiguous replication gap reason")
			}
			reason, found = info.GetReason(), true
		}
	}
	return reason, nil
}
