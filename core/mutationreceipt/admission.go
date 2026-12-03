package mutationreceipt

// AdmissionReader borrows a single committed active ledger cut for
// classification. Receipt returns an owned outcome. The reader must not
// reenter the Store; its transaction already holds the Store clock lock.
type AdmissionReader interface {
	Receipt(ID) (Receipt, bool, error)
	Group(GroupID) (count uint32, found bool, err error)
	GroupPosition(GroupID, uint32) (ID, bool, error)
	Contribution(ContribID) (ID, bool, error)
}

// AdmissionCut binds active evidence and charged capacity to one read cut.
type AdmissionCut struct {
	Reader  AdmissionReader
	Entries uint64
	Bytes   uint64
}

// ClassifyFrom uses the supplied cut for receipt and binding lookup. Reserve
// uses the entry and logical-byte totals from that same cut.
func (tx *Tx) ClassifyFrom(intents []Intent, cut AdmissionCut) (Classification, []Receipt, error) {
	if tx == nil || tx.closed || tx.mode != txUnclassified {
		return 0, nil, ErrTransactionState
	}
	if err := tx.validateAdmissionCut(cut); err != nil {
		return 0, nil, err
	}
	class, prior, err := tx.classify(intents, cut.Reader)
	if err == nil && class == Fresh {
		tx.usedEntries, tx.usedBytes = int(cut.Entries), cut.Bytes
	}
	return class, prior, err
}

func (tx *Tx) validateAdmissionCut(cut AdmissionCut) error {
	if cut.Reader == nil || cut.Entries > uint64(tx.store.maxEntries) || cut.Bytes > tx.store.maxBytes {
		return ErrInvalidSnapshot
	}
	return nil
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
