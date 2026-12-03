package mutationreceipt

// AdmissionReader borrows a single committed active ledger cut for local
// classification. Receipt returns an owned outcome. The reader must not
// reenter the Store; its transaction already holds the Store clock lock.
type AdmissionReader interface {
	Receipt(ID) (Receipt, bool, error)
	Group(GroupID) (count uint32, found bool, err error)
	GroupPosition(GroupID, uint32) (ID, bool, error)
	Contribution(ContribID) (ID, bool, error)
}

// ClassifyFrom uses the supplied cut for receipt and binding lookup. Reserve
// uses the entry and logical-byte totals from that same cut.
func (tx *Tx) ClassifyFrom(intents []Intent, source AdmissionReader, entries uint64, usedBytes uint64) (Classification, []Receipt, error) {
	if tx == nil || tx.closed || tx.mode != txUnclassified {
		return 0, nil, ErrTransactionState
	}
	if source == nil || entries > uint64(tx.store.maxEntries) || usedBytes > tx.store.maxBytes {
		return 0, nil, ErrInvalidSnapshot
	}
	class, prior, err := tx.classify(intents, source)
	if err == nil && class == Fresh {
		tx.usedEntries, tx.usedBytes = int(entries), usedBytes
	}
	return class, prior, err
}

type memoryAdmissionReader struct{ store *Store }

func (r memoryAdmissionReader) Receipt(id ID) (Receipt, bool, error) {
	row, found := r.store.receipts[id]
	return cloneReceipt(row), found, nil
}

func (r memoryAdmissionReader) Group(id GroupID) (uint32, bool, error) {
	group := r.store.groups[id]
	if group == nil {
		return 0, false, nil
	}
	return group.count, true, nil
}

func (r memoryAdmissionReader) GroupPosition(id GroupID, index uint32) (ID, bool, error) {
	group := r.store.groups[id]
	if group == nil {
		return ID{}, false, nil
	}
	member, found := group.get(index)
	return member, found, nil
}

func (r memoryAdmissionReader) Contribution(id ContribID) (ID, bool, error) {
	member, found := r.store.contributions[id]
	return member, found, nil
}
