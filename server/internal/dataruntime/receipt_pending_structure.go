package dataruntime

import (
	"unsafe"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/proto"
)

// A pending single-family Receipt owns the decoded intent and may retain one
// receiver-local WAL envelope. Reserve for the largest accepted projection
// before the queue acquires custody. Wire bytes already cover keys and opaque
// values. Put and Add share the immutable Original and Receipt arrays with
// their WAL envelope. Delete copies its key and Receipt arrays while borrowing
// string contents from the original.
func pendingReceiptStructureBytes(envelope receiptMutationEnvelope, limit int64) (int64, error) {
	var charge int64
	switch e := envelope.(type) {
	case *vertexPutReceiptEnvelope:
		charge = 2*int64(unsafe.Sizeof(*e)) +
			pendingSliceBytes(e.Original, cap(e.Original)) +
			pendingSliceBytes(e.Accepted, cap(e.Accepted)+len(e.Original)) +
			pendingReceiptRowsBytes(e.Receipts, false)
		return pendingReceiptMessagesBytes(e.Original, charge, limit)
	case *graphAddEffectEnvelope:
		charge = 2*int64(unsafe.Sizeof(*e)) +
			pendingSliceBytes(e.Original, cap(e.Original)) +
			pendingSliceBytes(e.ContribIDs, cap(e.ContribIDs)) +
			pendingSliceBytes(e.AcceptedIndexes, cap(e.AcceptedIndexes)+len(e.Original)) +
			pendingReceiptRowsBytes(e.Receipts, false)
		return pendingReceiptMessagesBytes(e.Original, charge, limit)
	case *vertexDeleteReceiptEnvelope:
		charge = 2*int64(unsafe.Sizeof(*e)) + pendingReceiptDeleteBytes(e.OriginalKeys, e.Accepted, e.Receipts)
	case *edgeDeleteReceiptEnvelope:
		charge = 2*int64(unsafe.Sizeof(*e)) + pendingReceiptDeleteBytes(e.OriginalKeys, e.Accepted, e.Receipts)
	case *edgeContributionDeleteReceiptEnvelope:
		charge = 2*int64(unsafe.Sizeof(*e)) + pendingReceiptDeleteBytes(e.OriginalKeys, e.Accepted, e.Receipts)
	default:
		return 0, protoschema.ErrUncertifiedRequestSchema
	}
	if charge > limit {
		return 0, protoschema.ErrRequestStructureLimit
	}
	return charge, nil
}

func pendingReceiptDeleteBytes[K comparable](keys []K, accepted []graphcache.IndexedDelete[K], receipts []mutationreceipt.Receipt) int64 {
	return pendingSliceBytes(keys, cap(keys)+len(keys)) +
		pendingSliceBytes(accepted, cap(accepted)+len(keys)) +
		pendingReceiptRowsBytes(receipts, true)
}

func pendingReceiptRowsBytes(receipts []mutationreceipt.Receipt, cloned bool) int64 {
	slots := cap(receipts)
	if cloned {
		slots += len(receipts)
	}
	bytes := pendingSliceBytes(receipts, slots)
	for _, receipt := range receipts {
		bytes += int64(cap(receipt.Result))
		if cloned {
			bytes += int64(len(receipt.Result))
		}
	}
	return bytes
}

func pendingSliceBytes[T any](_ []T, slots int) int64 {
	var item T
	return int64(slots) * int64(unsafe.Sizeof(item))
}

func pendingReceiptMessagesBytes[M proto.Message](messages []M, charge, limit int64) (int64, error) {
	if charge > limit {
		return 0, protoschema.ErrRequestStructureLimit
	}
	for _, message := range messages {
		bytes, err := protoschema.RetainedMessageStructureBytes(message, limit-charge)
		if err != nil {
			return 0, err
		}
		charge += bytes
	}
	return charge, nil
}
