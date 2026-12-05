package security

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"hash"
)

// CurrentReceiptOutput compiles each checked resource into a fixed-size output
// grant. The originating admission's immutable policy projection must still be
// current when the transport exposes that grant. The builder borrows resource
// strings only during Observe; it does not retain them for output.
type CurrentReceiptOutput struct {
	admission *Admission
	digest    hash.Hash
	remaining int
	denied    bool
	noDetail  bool
}

func (a *Admission) NewCurrentReceiptOutput(source [32]byte, count int) *CurrentReceiptOutput {
	if a == nil || a.current == nil {
		return nil
	}
	p := &CurrentReceiptOutput{admission: a, digest: sha256.New(), remaining: count}
	p.denied = source == [32]byte{} || count <= 0 || count > 1<<18
	_, _ = p.digest.Write([]byte("lantern/security/s2c/public-receipt-observations\x00\x01"))
	_, _ = p.digest.Write(source[:])
	_, _ = p.digest.Write(binary.BigEndian.AppendUint64(nil, uint64(count)))
	return p
}

// Observe checks both prospective projections. An authorization failure is
// recorded until all observations are classified and their projection is known.
func (p *CurrentReceiptOutput) Observe(resource PublicOutputResource, details []Action) {
	p.remaining--
	if p.denied {
		return
	}
	if !allowsCurrentReceiptResource(p.admission.Access(), resource) || len(details)+len(resource.Actions) > 32 {
		p.denied = true
		return
	}
	for _, action := range details {
		if !allowsCurrentReceiptAction(p.admission.Access(), resource, action) {
			p.noDetail = true
		}
	}
	_, _ = p.digest.Write(resource.Provenance[:])
	for _, key := range [...]string{resource.Key, resource.Head} {
		keyDigest := sha256.Sum256([]byte(key))
		_, _ = p.digest.Write(keyDigest[:])
	}
	for _, actions := range [...][]Action{resource.Actions, details} {
		_, _ = p.digest.Write([]byte{byte(len(actions))})
		for _, action := range actions {
			actionDigest := sha256.Sum256([]byte(action))
			_, _ = p.digest.Write(actionDigest[:])
		}
	}
}

func (p *CurrentReceiptOutput) Bind(ctx context.Context, blind bool) error {
	if p == nil {
		return nil
	}
	if p.denied || p.remaining != 0 || !blind && p.noDetail {
		return ErrPermissionDenied
	}
	var projection byte
	if blind {
		projection = 1
	}
	_, _ = p.digest.Write([]byte{projection})
	var digest [32]byte
	p.digest.Sum(digest[:0])
	return p.admission.currentOutput(ctx, "resources", digest)
}

func allowsCurrentReceiptResource(access *Access, resource PublicOutputResource) bool {
	if resource.Kind != OutputReceipt || resource.Provenance == [32]byte{} || resource.Tail != "" ||
		resource.Prefix != "" || resource.Key == "" && resource.Head != "" ||
		len(resource.Actions) == 0 || len(resource.Actions) > 32 {
		return false
	}
	for _, action := range resource.Actions {
		if !allowsCurrentReceiptAction(access, resource, action) {
			return false
		}
	}
	return true
}

func allowsCurrentReceiptAction(access *Access, resource PublicOutputResource, action Action) bool {
	if _, known := actionResource(action); !known {
		return false
	}
	switch {
	case resource.Head != "":
		return access.AllowsEdgeAction(action, resource.Key, resource.Head)
	case resource.Key != "":
		return access.Allows(action, resource.Key)
	default:
		return access.AllowsAll(action)
	}
}
