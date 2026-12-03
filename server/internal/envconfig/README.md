# Server environment schema and reader

[`schema.go`](schema.go) declares the names, parser kinds, defaults, and
operator descriptions of Server environment settings. `Reader` consumes a
captured `KEY=value` snapshot and owns the load's registration, presence checks,
parser diagnostics, and unknown-key suggestions. This package uses only Go's
standard library.

[commandenv](../../cmd/commandenv) captures the live environment at the command
boundary. [config](../config) and [provider](../../provider) turn schema values
into typed settings and enforce conditional requirements. [envdoc](../envdoc)
compares the default load's registry with the schema descriptions when it
generates the operator reference.
