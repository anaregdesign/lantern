# Server operational configuration

This package assembles typed operational settings for networking, lifecycle,
observability, graph limits, traversal, and Search. The focused structs and
their loaders live in the files for their feature. `Config.Validate` owns
semantic checks across those values. `CheckEnvironment` reports parser and
unknown-key findings after the caller has completed registration.

[envconfig](../envconfig) owns the variable schema, the input snapshot, and
primitive parsing. [query](../query) and [Core search](../../../core/search)
supply Search policy and analysis limits. [provider](../../provider) calls
`Load`, finishes its other loaders, and then checks the complete environment
before distributing the focused configurations.
