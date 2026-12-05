package dataruntime

import (
	"context"
	"crypto/sha256"
	"encoding/json"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/lantern/server/internal/security"
)

const (
	// Per item: fixed ID, Store identity and optional retired-policy cache,
	// detached observation and small deterministic request-digest scratch.
	receiptStatusPositionBytes = 512
	// All response fields have fixed widths, including the decoded Original.
	receiptStatusReplyBytes = 512
	// One reusable allowance covers the physical value, protobuf fields and
	// the decoded row, including valid historical keys beyond today's public
	// key limit. Charging each actual row width before authorization would
	// let a budget refusal reveal protected existence or provenance width.
	receiptStatusRowWork = 4 * tarpstorage.GraphMaxRecordBytes
)

type receiptStatusWork struct {
	finish func(uint64) error
}

func reserveReceiptStatusWork(ctx context.Context, count int, stored bool) (receiptStatusWork, error) {
	var work receiptStatusWork
	reserve := requestbudget.ResponseMaterializationFrom(ctx)
	if !stored || reserve == nil {
		return work, nil
	}
	if workspace := requestbudget.ResponseWorkspaceFrom(ctx); workspace.Reserve != nil && workspace.Finish != nil {
		reserve, work.finish = workspace.Reserve, workspace.Finish
	}
	bytes := (receiptStatusPositionBytes+receiptStatusReplyBytes)*uint64(count) + receiptStatusRowWork
	if err := reserve(bytes); err != nil {
		_ = work.settle(0)
		return work, err
	}
	return work, nil
}

func (work *receiptStatusWork) settle(retained uint64) error {
	finish := work.finish
	work.finish = nil
	if finish == nil {
		return nil
	}
	return finish(retained)
}

type receiptStatusProjection struct {
	observations []mutationreceipt.Observation
	access       *security.Access
	proof        *security.CurrentReceiptOutput
	proofErr     error
	denied       bool
	blind        bool
}

func newReceiptStatusProjection(ctx context.Context, req *pb.GetReceiptStatusesRequest, protected bool) (receiptStatusProjection, error) {
	count := len(req.GetOperationIds())
	p := receiptStatusProjection{observations: make([]mutationreceipt.Observation, count)}
	if !protected {
		return p, nil
	}
	admission, known := security.AdmissionFromContext(ctx)
	if !known {
		p.denied = true
		return p, nil
	}
	p.access = admission.Access()
	if p.access == nil {
		p.denied = true
		return p, nil
	}
	if _, current := admission.CurrentProfile(); current {
		source, err := currentDataRequestDigest(req)
		if err != nil {
			return p, err
		}
		p.proof = admission.NewCurrentReceiptOutput(source, count)
	}
	return p, nil
}

func (p *receiptStatusProjection) observeInMemory(i int, observation mutationreceipt.Observation) {
	var provenance [sha256.Size]byte
	if p.proof != nil && p.proofErr == nil && !p.denied && observation.Status == mutationreceipt.Confirmed {
		raw, err := json.Marshal(observation)
		p.proofErr = err
		provenance = sha256.Sum256(raw)
	}
	p.observe(i, observation, provenance)
}

func (p *receiptStatusProjection) observe(i int, observation mutationreceipt.Observation, provenance [sha256.Size]byte) {
	if p.denied {
		return
	}
	if p.access != nil {
		if observation.Status == mutationreceipt.Confirmed {
			if !allowsReceiptMutationResource(p.access, observation.Receipt) {
				p.denied = true
				return
			}
			p.blind = p.blind || !allowsReceiptResource(p.access, observation.Receipt)
		} else if !wholeReceiptAbsence(p.access) {
			p.denied = true
			return
		}
	}
	if p.proof != nil && p.proofErr == nil {
		if observation.Status != mutationreceipt.Confirmed {
			provenance = sha256.Sum256([]byte{byte(observation.Status)})
		}
		resource, details := receiptOutputResource(observation, provenance)
		p.proof.Observe(resource, details)
	}

	// Status never exposes provenance strings. An unsupported stored result
	// shape still fails the detailed projection after whole-batch auth; the
	// blind projection has always declined to interpret Original results.
	receipt := &observation.Receipt
	receipt.Resource = mutationreceipt.ResourceIdentity{}
	if len(receipt.Result) > 4 {
		receipt.Result = nil
	}
	p.observations[i] = observation
}
