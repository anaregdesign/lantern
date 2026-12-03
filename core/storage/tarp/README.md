# Tarp storage options

This package validates the typed cache and B+tree workspace budgets for one
Tarp handle. It applies the existing Full validation and record limit for
GraphStore and the Indexed validation and record limit for derived Search.
The value-cache minimum preserves single-record admission at each store's
maximum record size. Zero delegates to the Tarp defaults.

GraphStore and the Server Search adapter own their storage handles, including
reopen and close. This package returns their storage options as values and
provides the engine and cleaner accounting sampled by Server observability.
[GraphStore](../../graphstore/) · [Server data runtime](../../../server/internal/dataruntime/)
