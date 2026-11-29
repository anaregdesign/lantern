package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"connectrpc.com/connect"
	graphv1 "github.com/anaregdesign/lantern/pb/graph/v1"
	"golang.org/x/net/http2"
)

// rpcFailureClassification retains only fixed diagnostic categories. A wire
// error identifies a wire-encoded status, not its originating process or
// whether the mutation committed. Message classes describe exact literals; they
// do not independently prove a server execution branch.
type rpcFailureClassification struct {
	Source string
	Class  string
}

func classifyRPCFailure(err error) rpcFailureClassification {
	if err == nil {
		return rpcFailureClassification{}
	}
	result := rpcFailureClassification{Source: "client", Class: "unclassified"}
	if !connect.IsWireError(err) {
		result.Class = clientFailureClass(err)
		return result
	}
	result.Source = "wire"
	var rpcErr *connect.Error
	if !errors.As(err, &rpcErr) {
		return result
	}
	if rpcErr.Code() == connect.CodeFailedPrecondition {
		for _, detail := range rpcErr.Details() {
			if detail.Type() == "graph.v1.SearchErrorDetail" {
				message, _ := detail.Value()
				if problem, ok := message.(*graphv1.SearchErrorDetail); ok && problem.GetReason() == graphv1.SearchErrorReason_SEARCH_INDEX_INCOMPLETE {
					result.Class = "search_index_incomplete"
					return result
				}
			}
		}
		switch rpcErr.Message() {
		case "mutationreceipt: operation no longer provable":
			result.Class = "receipt_no_longer_provable"
		case "mutationreceipt: absent operation is not fresh":
			result.Class = "receipt_not_fresh"
		case "mutationreceipt: invalid clock":
			result.Class = "receipt_clock"
		}
		return result
	}
	if rpcErr.Code() != connect.CodeInternal {
		return result
	}
	// Match only complete, fixed messages from the existing Edge Add path.
	// Wrapped/joined messages containing any extra text remain unclassified;
	// no raw message or variable identity escapes this function.
	switch rpcErr.Message() {
	case "mutationreceipt: clock high-water persistence failed":
		result.Class = "receipt_high_water"
	case "mutationreceipt: invalid transaction state":
		result.Class = "receipt_transaction"
	case "staged Edge Add result alignment drift":
		result.Class = "result_alignment"
	case "staged Edge Add accepted index drift":
		result.Class = "accepted_index"
	case "receipt Edge Add could not stage contiguous origin seq":
		result.Class = "origin_stage"
	case "mutation origin state is unavailable":
		result.Class = "origin_state"
	case "graphcache: staged Add requires a publication gate",
		"graphcache: vertex prefix policy changed during staged Add":
		result.Class = "graph_stage"
	case "service: invalid receipt WAL union payload: invalid receipt Add origin, HLC, epoch, or policy metadata",
		"service: invalid receipt WAL union payload: invalid receipt Add request alignment or item count",
		"service: invalid receipt WAL union payload: zero receipt Add logical-call ID":
		result.Class = "envelope"
	case "internal server error":
		result.Class = "generic_internal"
	}
	return result
}

func clientFailureClass(err error) string {
	var reset http2.StreamError
	switch {
	case errors.As(err, &reset):
		switch reset.Code {
		case http2.ErrCodeInternal:
			return "http2_internal_reset"
		case http2.ErrCodeCancel:
			return "http2_cancel_reset"
		case http2.ErrCodeRefusedStream:
			return "http2_refused_stream"
		}
		return "http2_other_reset"
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.Is(err, io.EOF):
		return "eof"
	default:
		return "unclassified"
	}
}

// Emit each distinct fixed classification once per stage after the phase.
// Diagnostics exclude error text, identity, payload, and stream IDs.
func writeRPCFailureDiagnostics(w io.Writer, phase string, admission, lookup []rpcSample) {
	if w == nil {
		return
	}
	if phase != "warmup" && phase != "steady" {
		phase = "other"
	}
	encoder := json.NewEncoder(w)
	writeFailures := func(stage string, samples []rpcSample) {
		seen := make(map[[3]string]bool)
		for _, sample := range samples {
			if sample.status == "OK" {
				continue
			}
			status := rpcFailureStatus(sample.status)
			source := sample.failure.Source
			if source != "wire" && source != "client" {
				source = "probe_validation"
			}
			class := "unclassified"
			switch {
			case source == "client":
				switch sample.failure.Class {
				case "http2_internal_reset", "http2_cancel_reset", "http2_refused_stream", "http2_other_reset",
					"context_canceled", "deadline", "unexpected_eof", "eof":
					class = sample.failure.Class
				}
			case source == "wire" && status == "FailedPrecondition":
				switch sample.failure.Class {
				case "search_index_incomplete", "receipt_no_longer_provable", "receipt_not_fresh", "receipt_clock":
					class = sample.failure.Class
				}
			case source == "wire" && status == "Internal":
				switch sample.failure.Class {
				case "receipt_high_water", "receipt_transaction", "result_alignment", "accepted_index",
					"origin_stage", "origin_state", "graph_stage", "envelope", "generic_internal":
					class = sample.failure.Class
				}
			}
			key := [3]string{status, source, class}
			if seen[key] {
				continue
			}
			seen[key] = true
			if err := encoder.Encode(struct {
				Event  string `json:"event"`
				Phase  string `json:"phase"`
				Stage  string `json:"stage"`
				Status string `json:"status"`
				Source string `json:"source"`
				Class  string `json:"class"`
			}{"rpc_failure", phase, stage, status, source, class}); err != nil {
				return
			}
		}
	}
	writeFailures("admission", admission)
	writeFailures("lookup", lookup)
}

func rpcFailureStatus(status string) string {
	switch status {
	case "Canceled", "Unknown", "InvalidArgument", "DeadlineExceeded", "NotFound", "AlreadyExists",
		"PermissionDenied", "ResourceExhausted", "FailedPrecondition", "Aborted", "OutOfRange",
		"Unimplemented", "Internal", "Unavailable", "DataLoss", "Unauthenticated":
		return status
	default:
		return "Unknown"
	}
}
