package dataruntime

import (
	"crypto/sha256"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/internal/security"
)

// receiptOutputResource supplies mutation authority for both projection modes
// and the additional disclosure actions for a detailed whole-batch response.
func receiptOutputResource(observation mutationreceipt.Observation, provenance [sha256.Size]byte) (security.PublicOutputResource, []security.Action) {
	r := observation.Receipt
	resource := security.PublicOutputResource{
		Kind: security.OutputReceipt, Key: r.Resource.Key, Head: r.Resource.Head, Provenance: provenance,
	}
	if observation.Status != mutationreceipt.Confirmed {
		resource.Actions = []security.Action{security.ReceiptRead, security.VertexRead, security.EdgeRead}
		return resource, nil
	}
	switch r.Kind {
	case mutationreceipt.PutVertex:
		resource.Actions = []security.Action{security.VertexWrite}
		if r.LifecycleReduction || r.Resource == (mutationreceipt.ResourceIdentity{}) {
			resource.Actions = append(resource.Actions, security.VertexDelete)
		}
	case mutationreceipt.DeleteVertex:
		resource.Actions = []security.Action{security.VertexDelete}
	case mutationreceipt.CreateEdge:
		resource.Actions = []security.Action{security.EdgeCreate}
	case mutationreceipt.AddEdge:
		resource.Actions = []security.Action{security.EdgeAdd}
	case mutationreceipt.PutEdge:
		resource.Actions = []security.Action{security.EdgeWrite}
	case mutationreceipt.DeleteEdge, mutationreceipt.DeleteEdgeContribution:
		resource.Actions = []security.Action{security.EdgeDelete}
	}
	if r.Resource.Head != "" {
		return resource, []security.Action{security.ReceiptRead, security.EdgeRead}
	}
	return resource, []security.Action{security.ReceiptRead, security.VertexRead}
}
