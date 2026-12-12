package dataruntime

import (
	"errors"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

var errUnprovenReceiptResource = errors.New("receipt lacks original resource provenance")

// Original canonical envelopes, not status callers, supply these identities.
// Embedded calls without a namespace have no logical resource binding.
// Physical data keys are decoded exactly once.
func receiptResourceIdentity(format, key, head string) (mutationreceipt.ResourceIdentity, error) {
	if format == "" {
		return mutationreceipt.ResourceIdentity{}, nil
	}
	if format != keyspace.Version {
		return mutationreceipt.ResourceIdentity{}, keyspace.ErrInvalidKey
	}
	logical, err := keyspace.PhysicalKey(key).Decode()
	if err != nil {
		return mutationreceipt.ResourceIdentity{}, err
	}
	resource := mutationreceipt.ResourceIdentity{Key: string(logical)}
	if head != "" {
		logicalHead, err := keyspace.PhysicalKey(head).Decode()
		if err != nil {
			return mutationreceipt.ResourceIdentity{}, err
		}
		resource.Head = string(logicalHead)
	}
	return resource, nil
}

func receiptResourceMatches(receipt mutationreceipt.Receipt, format, key, head string) bool {
	resource, err := receiptResourceIdentity(format, key, head)
	return err == nil && receipt.Resource == resource
}
