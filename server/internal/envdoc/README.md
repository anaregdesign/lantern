# Environment reference renderer

`Render` compares the settings registered by a default load with the operator
descriptions from [envconfig](../envconfig). It reports drift in either
direction before emitting a deterministic Markdown table. Retired settings
have a separate reference section.

The [envdoc command](cmd) constructs the default registry and calls the renderer.
Its generated output is [docs/env.md](../../../docs/env.md).
