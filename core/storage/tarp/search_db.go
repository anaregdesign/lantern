package tarpstorage

import (
	"context"
	"fmt"

	"github.com/anaregdesign/tarp"
)

type nativeSearchDB = tarp.DB

// SearchDB owns a derived store whose records fit the Search read workspace.
// Only its openers can install an engine handle.
type SearchDB struct{ *nativeSearchDB }

// OpenSearch opens or creates a derived store with a bounded record width.
func OpenSearch(ctx context.Context, dir string, opts tarp.Options) (*SearchDB, error) {
	return openSearch(ctx, dir, opts, tarp.OpenContext)
}

// OpenExistingSearch opens a derived store without creating it.
func OpenExistingSearch(ctx context.Context, dir string, opts tarp.Options) (*SearchDB, error) {
	return openSearch(ctx, dir, opts, tarp.OpenExisting)
}

func openSearch(ctx context.Context, dir string, opts tarp.Options, open func(context.Context, string, tarp.Options) (*tarp.DB, error)) (*SearchDB, error) {
	if opts.IndexMode != tarp.IndexBTree {
		return nil, fmt.Errorf("%w: derived Search requires the bounded B-tree index", tarp.ErrInvalidOptions)
	}
	if opts.MaxRecordBytes > searchMaxRecordBytes {
		return nil, fmt.Errorf("%w: derived Search record limit exceeds %d bytes", tarp.ErrInvalidOptions, searchMaxRecordBytes)
	}
	if opts.MaxRecordBytes == 0 {
		opts.MaxRecordBytes = searchMaxRecordBytes
	}
	db, err := open(ctx, dir, opts)
	if err != nil {
		return nil, err
	}
	return &SearchDB{nativeSearchDB: db}, nil
}

// Observe reports the accounting for this derived store.
func (db *SearchDB) Observe(btreeBudgetBytes int64) Observation {
	if db == nil {
		return Observation{}
	}
	return Observe(db.nativeSearchDB, btreeBudgetBytes)
}
