# Mutation receipts

This package owns receipt identity and lifecycle bookkeeping, bounded
resource admission, and the active and retired epoch catalogs.
`Store` applies lifecycle rules using the identity, intent, and resource
types. Snapshot code projects or restores store and catalog state.

[HLC](../hlc/) supplies causal timestamps. Server data execution and
provider code decide when to admit and commit a receipt; Server backup
consumes its typed snapshot state.
